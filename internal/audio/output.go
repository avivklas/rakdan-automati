package audio

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"time"
)

// OutputSink consumes real-time interleaved stereo float32 PCM blocks from AudioMixer.
type OutputSink interface {
	WriteFrames(interleaved []float32) error
	Close() error
}

// ClockedNullSink paces audio output in real time without requiring physical audio hardware.
type ClockedNullSink struct {
	SampleRate int
	Channels   int
	FastMode   bool // If true, skips real-time sleeping (useful in automated tests)
	nextTick   time.Time
}

// NewClockedNullSink creates a paced virtual audio sink.
func NewClockedNullSink(sampleRate, channels int, fastMode bool) *ClockedNullSink {
	if sampleRate <= 0 {
		sampleRate = DefaultSampleRate
	}
	if channels <= 0 {
		channels = DefaultChannels
	}
	return &ClockedNullSink{
		SampleRate: sampleRate,
		Channels:   channels,
		FastMode:   fastMode,
	}
}

func (s *ClockedNullSink) WriteFrames(interleaved []float32) error {
	if s.FastMode || len(interleaved) == 0 {
		return nil
	}
	frames := len(interleaved) / s.Channels
	blockDur := time.Duration(float64(frames) / float64(s.SampleRate) * float64(time.Second))
	now := time.Now()
	if s.nextTick.IsZero() || now.Sub(s.nextTick) > 250*time.Millisecond {
		s.nextTick = now.Add(blockDur)
		time.Sleep(blockDur)
		return nil
	}
	s.nextTick = s.nextTick.Add(blockDur)
	if wait := time.Until(s.nextTick); wait > 0 {
		time.Sleep(wait)
	}
	return nil
}

func (s *ClockedNullSink) Close() error { return nil }

// ALSAOutput pipes 16-bit stereo PCM to Raspberry Pi / Linux speakers via aplay
// without requiring CGo, enabling effortless cross-compilation to ARM64/ARMv7.
// If the ALSA device is unavailable or aplay exits, it logs the error and falls back
// to real-time ClockedNullSink pacing (retrying periodically) so the DJ engine and
// Live Monitor never stall or spin at 100% CPU.
type ALSAOutput struct {
	Device     string
	SampleRate int
	Channels   int

	mu            sync.Mutex
	cmd           *exec.Cmd
	stdin         io.WriteCloser
	stderrBuf     limitedBuffer
	pcmBuf        []byte
	started       bool
	nextRetryAt   time.Time
	fallbackPacer *ClockedNullSink
}

type limitedBuffer struct {
	data []byte
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	const maxBytes = 1024
	if len(b.data) < maxBytes {
		rem := maxBytes - len(b.data)
		if len(p) > rem {
			b.data = append(b.data, p[:rem]...)
		} else {
			b.data = append(b.data, p...)
		}
	}
	return len(p), nil
}

// NewALSAOutput creates an ALSA audio output sink targeting the specified ALSA device (e.g. "default", "hw:0,0").
func NewALSAOutput(device string, sampleRate, channels int) *ALSAOutput {
	if device == "" {
		device = "default"
	}
	if sampleRate <= 0 {
		sampleRate = DefaultSampleRate
	}
	if channels <= 0 {
		channels = DefaultChannels
	}
	return &ALSAOutput{
		Device:        device,
		SampleRate:    sampleRate,
		Channels:      channels,
		fallbackPacer: NewClockedNullSink(sampleRate, channels, false),
	}
}

func (a *ALSAOutput) ensureStarted() error {
	if a.started {
		return nil
	}
	if !a.nextRetryAt.IsZero() && time.Now().Before(a.nextRetryAt) {
		return fmt.Errorf("alsa device %q temporarily unavailable (retry scheduled)", a.Device)
	}
	a.stderrBuf.data = nil
	cmd := exec.Command(
		"aplay",
		"-q",
		"-t", "raw",
		"-f", "S16_LE",
		"-c", fmt.Sprintf("%d", a.Channels),
		"-r", fmt.Sprintf("%d", a.SampleRate),
		"-D", a.Device,
	)
	cmd.Stderr = &a.stderrBuf
	stdin, err := cmd.StdinPipe()
	if err != nil {
		a.nextRetryAt = time.Now().Add(5 * time.Second)
		return fmt.Errorf("aplay stdin pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		a.nextRetryAt = time.Now().Add(5 * time.Second)
		return fmt.Errorf("start aplay on device %q: %w", a.Device, err)
	}
	a.cmd = cmd
	a.stdin = stdin
	a.started = true
	return nil
}

func (a *ALSAOutput) resetLocked() {
	if !a.started {
		return
	}
	a.started = false
	if a.stdin != nil {
		_ = a.stdin.Close()
		a.stdin = nil
	}
	if a.cmd != nil {
		_ = a.cmd.Wait()
		a.cmd = nil
	}
	msg := string(a.stderrBuf.data)
	if msg != "" {
		fmt.Fprintf(os.Stderr, "[audio] aplay (%s) stopped: %s (falling back to virtual clock; retrying in 5s)\n", a.Device, msg)
	}
	a.nextRetryAt = time.Now().Add(5 * time.Second)
}

func (a *ALSAOutput) WriteFrames(interleaved []float32) error {
	a.mu.Lock()
	if err := a.ensureStarted(); err != nil {
		a.mu.Unlock()
		return a.fallbackPacer.WriteFrames(interleaved)
	}
	a.pcmBuf = Float32ToInt16Bytes(interleaved, a.pcmBuf)
	_, err := a.stdin.Write(a.pcmBuf)
	if err != nil {
		a.resetLocked()
		a.mu.Unlock()
		return a.fallbackPacer.WriteFrames(interleaved)
	}
	a.mu.Unlock()
	return nil
}

// Release closes any running aplay child process immediately so other services
// (such as Raspotify/librespot) can claim the Raspberry Pi ALSA speakers cleanly
// while the local DSP mixer is idle or stopped.
func (a *ALSAOutput) Release() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.started {
		return
	}
	a.started = false
	if a.stdin != nil {
		_ = a.stdin.Close()
		a.stdin = nil
	}
	if a.cmd != nil {
		_ = a.cmd.Wait()
		a.cmd = nil
	}
	a.nextRetryAt = time.Time{}
}

func (a *ALSAOutput) Close() error {
	a.Release()
	return nil
}

// WAVFileOutput records the live mixer output directly to a WAV file on disk.
type WAVFileOutput struct {
	mu         sync.Mutex
	file       *os.File
	sampleRate int
	channels   int
	dataBytes  uint32
	pcmBuf     []byte
}

// NewWAVFileOutput opens a WAV file for writing live mixed audio.
func NewWAVFileOutput(path string, sampleRate, channels int) (*WAVFileOutput, error) {
	if sampleRate <= 0 {
		sampleRate = DefaultSampleRate
	}
	if channels <= 0 {
		channels = DefaultChannels
	}
	f, err := os.Create(path)
	if err != nil {
		return nil, err
	}
	if err := WriteWAVHeader(f, sampleRate, channels, 16, 0); err != nil {
		_ = f.Close()
		return nil, err
	}
	return &WAVFileOutput{
		file:       f,
		sampleRate: sampleRate,
		channels:   channels,
	}, nil
}

func (w *WAVFileOutput) WriteFrames(interleaved []float32) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.file == nil {
		return nil
	}
	w.pcmBuf = Float32ToInt16Bytes(interleaved, w.pcmBuf)
	n, err := w.file.Write(w.pcmBuf)
	w.dataBytes += uint32(n)
	return err
}

func (w *WAVFileOutput) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.file == nil {
		return nil
	}
	// Patch final RIFF/data byte lengths at the start of the file.
	if _, err := w.file.Seek(0, io.SeekStart); err == nil {
		_ = WriteWAVHeader(w.file, w.sampleRate, w.channels, 16, w.dataBytes)
	}
	err := w.file.Close()
	w.file = nil
	return err
}

// MonitorHub fans out raw S16_LE PCM chunks to browser clients listening on /api/audio/monitor.
type MonitorHub struct {
	mu      sync.RWMutex
	clients map[chan []byte]struct{}
	pcmBuf  []byte
}

// NewMonitorHub creates a non-blocking audio stream hub for remote live monitoring.
func NewMonitorHub() *MonitorHub {
	return &MonitorHub{
		clients: make(map[chan []byte]struct{}),
	}
}

// Subscribe registers a listener channel that receives S16_LE PCM packets.
func (h *MonitorHub) Subscribe() (<-chan []byte, func()) {
	ch := make(chan []byte, 64)
	h.mu.Lock()
	h.clients[ch] = struct{}{}
	h.mu.Unlock()
	return ch, func() {
		h.mu.Lock()
		if _, ok := h.clients[ch]; ok {
			delete(h.clients, ch)
			close(ch)
		}
		h.mu.Unlock()
	}
}

// Broadcast converts float32 frames to S16_LE bytes and pushes to all active listeners without blocking.
func (h *MonitorHub) Broadcast(interleaved []float32) {
	h.mu.RLock()
	if len(h.clients) == 0 {
		h.mu.RUnlock()
		return
	}
	raw := Float32ToInt16Bytes(interleaved, nil)
	for ch := range h.clients {
		select {
		case ch <- raw:
		default:
			// Drop frame for slow browser client rather than stalling real-time audio.
		}
	}
	h.mu.RUnlock()
}

// TeeSink writes mixed PCM to a primary OutputSink and fans out copies to MonitorHub (and optional recorder).
type TeeSink struct {
	Primary  OutputSink
	Monitor  *MonitorHub
	Recorder OutputSink
}

func (t *TeeSink) WriteFrames(interleaved []float32) error {
	if t.Monitor != nil {
		t.Monitor.Broadcast(interleaved)
	}
	if t.Recorder != nil {
		_ = t.Recorder.WriteFrames(interleaved)
	}
	if t.Primary != nil {
		return t.Primary.WriteFrames(interleaved)
	}
	return nil
}

// Release forwards idle release to Primary when supported (e.g. ALSAOutput).
func (t *TeeSink) Release() {
	if t.Primary != nil {
		if r, ok := t.Primary.(interface{ Release() }); ok {
			r.Release()
		}
	}
}

func (t *TeeSink) Close() error {
	var firstErr error
	if t.Primary != nil {
		if err := t.Primary.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if t.Recorder != nil {
		if err := t.Recorder.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}
