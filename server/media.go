package main

// Audio pipeline. Every announcement becomes one MP3 clip (the one format
// Chromecast, Sonos, DLNA renderers and browsers all play): optional chime,
// then the voice, loudness-normalised, with a little silence at the start
// because many speakers clip the first few hundred milliseconds.

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

type Clip struct {
	ID       string        `json:"id"`
	Path     string        `json:"-"`
	Duration time.Duration `json:"-"`
	Seconds  float64       `json:"seconds"`
}

type TTSConfig struct {
	URL    string // OpenAI-compatible /v1/audio/speech endpoint
	Model  string
	Voice  string
	APIKey string
	Espeak string // espeak-ng voice when URL is empty
}

type Media struct {
	dir      string // clips
	chimeDir string
	tts      TTSConfig
	keep     int
}

// chime name -> note list. Each note: frequency (Hz, 0 = rest), seconds.
var chimes = map[string][][2]float64{
	"dingdong": {{659.25, 0.55}, {523.25, 1.1}},
	"chime":    {{523.25, 0.22}, {659.25, 0.22}, {783.99, 0.9}},
	"doorbell": {{1046.5, 0.6}, {783.99, 1.2}},
	"alert":    {{987.77, 0.14}, {0, 0.08}, {987.77, 0.14}, {0, 0.08}, {987.77, 0.3}},
	"gentle":   {{392.0, 0.5}, {523.25, 1.2}},
}

func chimeNames() []string {
	out := make([]string, 0, len(chimes))
	for k := range chimes {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func NewMedia(configDir string, tts TTSConfig) (*Media, error) {
	m := &Media{dir: filepath.Join(configDir, "clips"), chimeDir: filepath.Join(configDir, "chimes"), tts: tts, keep: 60}
	for _, d := range []string{m.dir, m.chimeDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return nil, err
		}
	}
	return m, nil
}

// PrepareChimes renders the built-in chimes to WAV once.
func (m *Media) PrepareChimes(ctx context.Context) {
	for name, notes := range chimes {
		out := filepath.Join(m.chimeDir, name+".wav")
		if _, err := os.Stat(out); err == nil {
			continue
		}
		var parts, labels []string
		for i, n := range notes {
			l := fmt.Sprintf("n%d", i)
			expr := "0"
			if n[0] > 0 {
				f := strconv.FormatFloat(n[0], 'f', 2, 64)
				// Bell-ish tone: fundamental + soft overtones, exponential decay.
				expr = fmt.Sprintf("0.55*(sin(2*PI*%[1]s*t)+0.35*sin(4*PI*%[1]s*t)+0.12*sin(6*PI*%[1]s*t))*exp(-3.2*t)*min(1\\,t*200)", f)
			}
			parts = append(parts, fmt.Sprintf("aevalsrc='%s':s=44100:d=%.2f[%s]", expr, n[1], l))
			labels = append(labels, "["+l+"]")
		}
		graph := strings.Join(parts, ";") + ";" + strings.Join(labels, "") +
			fmt.Sprintf("concat=n=%d:v=0:a=1,aformat=channel_layouts=stereo[out]", len(notes))
		cmd := exec.CommandContext(ctx, "ffmpeg", "-hide_banner", "-loglevel", "error", "-y",
			"-filter_complex", graph, "-map", "[out]", out)
		if b, err := cmd.CombinedOutput(); err != nil {
			log.Printf("media: chime %s: %v %s", name, err, b)
		}
	}
}

func newClipID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

var clipIDRe = regexp.MustCompile(`^[0-9a-f]{32}$`)

// ClipPath returns the file for a clip id, or "" if the id is malformed.
func (m *Media) ClipPath(id string) string {
	if !clipIDRe.MatchString(id) {
		return ""
	}
	return filepath.Join(m.dir, id+".mp3")
}

// Build turns optional voice audio (any format ffmpeg reads) plus an
// optional chime into a normalised MP3 clip.
func (m *Media) Build(ctx context.Context, voice string, chime string) (Clip, error) {
	if voice == "" && chime == "" {
		return Clip{}, errors.New("nothing to play")
	}
	if chime != "" {
		if _, ok := chimes[chime]; !ok {
			return Clip{}, fmt.Errorf("unknown chime %q", chime)
		}
	}
	id := newClipID()
	out := filepath.Join(m.dir, id+".mp3")
	args := []string{"-hide_banner", "-loglevel", "error", "-y"}
	norm := "aresample=44100,aformat=sample_fmts=fltp:channel_layouts=stereo"
	var graph string
	switch {
	case chime != "" && voice != "":
		args = append(args, "-i", filepath.Join(m.chimeDir, chime+".wav"), "-i", voice)
		graph = "[0:a]" + norm + "[c];[1:a]loudnorm=I=-16:TP=-1.5:LRA=11," + norm + "[v];[c][v]concat=n=2:v=0:a=1"
	case chime != "":
		args = append(args, "-i", filepath.Join(m.chimeDir, chime+".wav"))
		graph = "[0:a]" + norm
	default:
		args = append(args, "-i", voice)
		graph = "[0:a]loudnorm=I=-16:TP=-1.5:LRA=11," + norm
	}
	graph += ",adelay=500:all=1,apad=pad_dur=0.5[out]"
	args = append(args, "-filter_complex", graph, "-map", "[out]", "-c:a", "libmp3lame", "-b:a", "160k", out)
	cctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	if b, err := exec.CommandContext(cctx, "ffmpeg", args...).CombinedOutput(); err != nil {
		os.Remove(out)
		return Clip{}, fmt.Errorf("ffmpeg: %v: %s", err, strings.TrimSpace(string(b)))
	}
	d := probeDuration(ctx, out)
	m.prune()
	return Clip{ID: id, Path: out, Duration: d, Seconds: d.Seconds()}, nil
}

// BuildFromReader stores uploaded audio in a temp file and builds a clip.
func (m *Media) BuildFromReader(ctx context.Context, r io.Reader, chime string) (Clip, error) {
	f, err := os.CreateTemp("", "intercom-in-*")
	if err != nil {
		return Clip{}, err
	}
	defer os.Remove(f.Name())
	n, err := io.Copy(f, io.LimitReader(r, 25<<20))
	f.Close()
	if err != nil {
		return Clip{}, err
	}
	if n < 100 {
		return Clip{}, errors.New("recording is empty")
	}
	return m.Build(ctx, f.Name(), chime)
}

// BuildFromText runs text-to-speech and builds a clip.
func (m *Media) BuildFromText(ctx context.Context, text, chime, voice string) (Clip, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return Clip{}, errors.New("text is empty")
	}
	if len(text) > 1000 {
		text = text[:1000]
	}
	f, err := os.CreateTemp("", "intercom-tts-*")
	if err != nil {
		return Clip{}, err
	}
	f.Close()
	defer os.Remove(f.Name())
	if err := m.speak(ctx, text, voice, f.Name()); err != nil {
		return Clip{}, err
	}
	return m.Build(ctx, f.Name(), chime)
}

func (m *Media) TTSEngine() string {
	if m.tts.URL != "" {
		return "openai-compatible"
	}
	if _, err := exec.LookPath("espeak-ng"); err == nil {
		return "espeak-ng"
	}
	return ""
}

func (m *Media) speak(ctx context.Context, text, voice, out string) error {
	if m.tts.URL != "" {
		if voice == "" {
			voice = m.tts.Voice
		}
		body, _ := json.Marshal(map[string]any{
			"model": m.tts.Model, "input": text, "voice": voice, "response_format": "mp3",
		})
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, m.tts.URL, bytes.NewReader(body))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		if m.tts.APIKey != "" {
			req.Header.Set("Authorization", "Bearer "+m.tts.APIKey)
		}
		resp, err := (&http.Client{Timeout: 60 * time.Second}).Do(req)
		if err != nil {
			return fmt.Errorf("tts: %w", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			b, _ := io.ReadAll(io.LimitReader(resp.Body, 500))
			return fmt.Errorf("tts: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
		}
		f, err := os.Create(out)
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = io.Copy(f, io.LimitReader(resp.Body, 25<<20))
		return err
	}
	if _, err := exec.LookPath("espeak-ng"); err != nil {
		return errors.New("no text-to-speech engine: install espeak-ng or set TTS_URL")
	}
	if voice == "" {
		voice = m.tts.Espeak
	}
	cmd := exec.CommandContext(ctx, "espeak-ng", "-v", voice, "-s", "155", "-w", out, "--stdin")
	cmd.Stdin = strings.NewReader(text)
	if b, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("espeak-ng: %v: %s", err, b)
	}
	return nil
}

func probeDuration(ctx context.Context, path string) time.Duration {
	out, err := exec.CommandContext(ctx, "ffprobe", "-v", "error", "-show_entries", "format=duration",
		"-of", "default=noprint_wrappers=1:nokey=1", path).Output()
	if err != nil {
		return 10 * time.Second
	}
	f, err := strconv.ParseFloat(strings.TrimSpace(string(out)), 64)
	if err != nil {
		return 10 * time.Second
	}
	return time.Duration(f * float64(time.Second))
}

// prune keeps the newest m.keep clips.
func (m *Media) prune() {
	entries, err := os.ReadDir(m.dir)
	if err != nil || len(entries) <= m.keep {
		return
	}
	type fi struct {
		name string
		mod  time.Time
	}
	var files []fi
	for _, e := range entries {
		if info, err := e.Info(); err == nil && strings.HasSuffix(e.Name(), ".mp3") {
			files = append(files, fi{e.Name(), info.ModTime()})
		}
	}
	sort.Slice(files, func(i, j int) bool { return files[i].mod.After(files[j].mod) })
	for _, f := range files[min(m.keep, len(files)):] {
		os.Remove(filepath.Join(m.dir, f.name))
	}
}
