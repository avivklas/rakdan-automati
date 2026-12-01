package audio

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"time"
)

const (
	DefaultSampleRate = 44100
	DefaultChannels   = 2
)

// Buffer holds interleaved stereo float32 PCM samples normalized to [-1.0, 1.0].
type Buffer struct {
	SampleRate int
	Channels   int
	Samples    []float32
}

// NewBuffer allocates a zeroed PCM buffer for the given number of frames.
func NewBuffer(sampleRate, channels, frames int) *Buffer {
	if sampleRate <= 0 {
		sampleRate = DefaultSampleRate
	}
	if channels <= 0 {
		channels = DefaultChannels
	}
	return &Buffer{
		SampleRate: sampleRate,
		Channels:   channels,
		Samples:    make([]float32, frames*channels),
	}
}

// NumFrames returns the number of audio frames (samples per channel).
func (b *Buffer) NumFrames() int {
	if b == nil || b.Channels <= 0 {
		return 0
	}
	return len(b.Samples) / b.Channels
}

// Duration returns the total playback duration of the buffer.
func (b *Buffer) Duration() time.Duration {
	if b == nil || b.SampleRate <= 0 {
		return 0
	}
	return time.Duration(float64(b.NumFrames()) / float64(b.SampleRate) * float64(time.Second))
}

// FrameForDuration converts a timestamp into a frame index clamped to buffer bounds.
func (b *Buffer) FrameForDuration(d time.Duration) float64 {
	if b == nil || b.SampleRate <= 0 {
		return 0
	}
	f := d.Seconds() * float64(b.SampleRate)
	maxF := float64(b.NumFrames())
	if f < 0 {
		return 0
	}
	if f > maxF {
		return maxF
	}
	return f
}

// DurationForFrame converts a frame position to time.Duration.
func (b *Buffer) DurationForFrame(frame float64) time.Duration {
	if b == nil || b.SampleRate <= 0 {
		return 0
	}
	return time.Duration(frame / float64(b.SampleRate) * float64(time.Second))
}

// SampleStereoInterpolated reads a stereo frame at fractional index pos using
// 4-point cubic Hermite (Catmull-Rom) interpolation for clean pitch/tempo shifting.
func (b *Buffer) SampleStereoInterpolated(pos float64) (float32, float32) {
	n := b.NumFrames()
	if n == 0 || pos < 0 || pos >= float64(n) {
		return 0, 0
	}
	i1 := int(math.Floor(pos))
	frac := float32(pos - float64(i1))

	i0 := i1 - 1
	if i0 < 0 {
		i0 = 0
	}
	i2 := i1 + 1
	if i2 >= n {
		i2 = n - 1
	}
	i3 := i1 + 2
	if i3 >= n {
		i3 = n - 1
	}

	if b.Channels == 1 {
		v := hermite(b.Samples[i0], b.Samples[i1], b.Samples[i2], b.Samples[i3], frac)
		return v, v
	}

	ch := b.Channels
	l := hermite(b.Samples[i0*ch], b.Samples[i1*ch], b.Samples[i2*ch], b.Samples[i3*ch], frac)
	r := hermite(b.Samples[i0*ch+1], b.Samples[i1*ch+1], b.Samples[i2*ch+1], b.Samples[i3*ch+1], frac)
	return l, r
}

func hermite(y0, y1, y2, y3, t float32) float32 {
	c0 := y1
	c1 := 0.5 * (y2 - y0)
	c2 := y0 - 2.5*y1 + 2.0*y2 - 0.5*y3
	c3 := 0.5*(y3-y0) + 1.5*(y1-y2)
	return ((c3*t+c2)*t+c1)*t + c0
}

// ToMono collapses the PCM buffer to mono float64 samples for DSP analysis.
func (b *Buffer) ToMono() []float64 {
	n := b.NumFrames()
	out := make([]float64, n)
	if b.Channels == 1 {
		for i := 0; i < n; i++ {
			out[i] = float64(b.Samples[i])
		}
		return out
	}
	invCh := 1.0 / float64(b.Channels)
	for i := 0; i < n; i++ {
		var sum float64
		base := i * b.Channels
		for c := 0; c < b.Channels; c++ {
			sum += float64(b.Samples[base+c])
		}
		out[i] = sum * invCh
	}
	return out
}

// Int16PCMToBuffer converts raw little-endian signed 16-bit PCM bytes into a Buffer.
func Int16PCMToBuffer(raw []byte, sampleRate, channels int) *Buffer {
	if sampleRate <= 0 {
		sampleRate = DefaultSampleRate
	}
	if channels <= 0 {
		channels = DefaultChannels
	}
	numSamples := len(raw) / 2
	frames := numSamples / channels
	buf := NewBuffer(sampleRate, channels, frames)
	for i := 0; i < frames*channels; i++ {
		s := int16(binary.LittleEndian.Uint16(raw[i*2 : i*2+2]))
		buf.Samples[i] = float32(s) / 32768.0
	}
	return buf
}

// Float32ToInt16Bytes converts interleaved float32 samples in [-1, 1] to S16_LE PCM bytes.
func Float32ToInt16Bytes(samples []float32, dst []byte) []byte {
	need := len(samples) * 2
	if cap(dst) < need {
		dst = make([]byte, need)
	} else {
		dst = dst[:need]
	}
	for i, s := range samples {
		if s > 1.0 {
			s = 1.0
		} else if s < -1.0 {
			s = -1.0
		}
		v := int16(math.Round(float64(s) * 32767.0))
		binary.LittleEndian.PutUint16(dst[i*2:i*2+2], uint16(v))
	}
	return dst
}

// WriteWAV encodes the Buffer as a standard 16-bit PCM RIFF/WAVE stream.
func (b *Buffer) WriteWAV(w io.Writer) error {
	if b == nil {
		return errors.New("nil audio buffer")
	}
	dataBytes := uint32(len(b.Samples) * 2)
	if err := WriteWAVHeader(w, b.SampleRate, b.Channels, 16, dataBytes); err != nil {
		return err
	}
	pcm := Float32ToInt16Bytes(b.Samples, nil)
	_, err := w.Write(pcm)
	return err
}

// WriteWAVHeader writes a RIFF/WAVE PCM header. Pass dataSize=0xFFFFFFFF for live streaming WAV.
func WriteWAVHeader(w io.Writer, sampleRate, channels, bitsPerSample int, dataSize uint32) error {
	byteRate := uint32(sampleRate * channels * (bitsPerSample / 8))
	blockAlign := uint16(channels * (bitsPerSample / 8))
	var riffSize uint32 = 0xFFFFFFFF
	if dataSize != 0xFFFFFFFF {
		riffSize = 36 + dataSize
	}

	var hdr [44]byte
	copy(hdr[0:4], "RIFF")
	binary.LittleEndian.PutUint32(hdr[4:8], riffSize)
	copy(hdr[8:12], "WAVE")
	copy(hdr[12:16], "fmt ")
	binary.LittleEndian.PutUint32(hdr[16:20], 16)
	binary.LittleEndian.PutUint16(hdr[20:22], 1) // PCM
	binary.LittleEndian.PutUint16(hdr[22:24], uint16(channels))
	binary.LittleEndian.PutUint32(hdr[24:28], uint32(sampleRate))
	binary.LittleEndian.PutUint32(hdr[28:32], byteRate)
	binary.LittleEndian.PutUint16(hdr[32:34], blockAlign)
	binary.LittleEndian.PutUint16(hdr[34:36], uint16(bitsPerSample))
	copy(hdr[36:40], "data")
	binary.LittleEndian.PutUint32(hdr[40:44], dataSize)
	_, err := w.Write(hdr[:])
	return err
}

// ReadWAV decodes a standard uncompressed PCM (16-bit int or 32-bit float) WAV stream.
func ReadWAV(r io.Reader) (*Buffer, error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}
	if len(data) < 44 || string(data[0:4]) != "RIFF" || string(data[8:12]) != "WAVE" {
		return nil, errors.New("invalid WAV header")
	}

	var (
		audioFormat   uint16
		channels      uint16
		sampleRate    uint32
		bitsPerSample uint16
		pcmData       []byte
	)

	offset := 12
	for offset+8 <= len(data) {
		chunkID := string(data[offset : offset+4])
		chunkSize := int(binary.LittleEndian.Uint32(data[offset+4 : offset+8]))
		offset += 8
		if offset+chunkSize > len(data) {
			chunkSize = len(data) - offset
		}
		chunk := data[offset : offset+chunkSize]
		switch chunkID {
		case "fmt ":
			if len(chunk) < 16 {
				return nil, errors.New("truncated fmt chunk")
			}
			audioFormat = binary.LittleEndian.Uint16(chunk[0:2])
			channels = binary.LittleEndian.Uint16(chunk[2:4])
			sampleRate = binary.LittleEndian.Uint32(chunk[4:8])
			bitsPerSample = binary.LittleEndian.Uint16(chunk[14:16])
		case "data":
			pcmData = chunk
		}
		offset += chunkSize
		if chunkSize%2 == 1 {
			offset++
		}
	}

	if pcmData == nil || channels == 0 || sampleRate == 0 {
		return nil, errors.New("missing fmt or data chunk in WAV")
	}

	switch {
	case audioFormat == 1 && bitsPerSample == 16:
		return Int16PCMToBuffer(pcmData, int(sampleRate), int(channels)), nil
	case audioFormat == 3 && bitsPerSample == 32:
		numSamples := len(pcmData) / 4
		frames := numSamples / int(channels)
		buf := NewBuffer(int(sampleRate), int(channels), frames)
		for i := 0; i < frames*int(channels); i++ {
			bits := binary.LittleEndian.Uint32(pcmData[i*4 : i*4+4])
			buf.Samples[i] = math.Float32frombits(bits)
		}
		return buf, nil
	default:
		return nil, fmt.Errorf("unsupported WAV format=%d bits=%d", audioFormat, bitsPerSample)
	}
}
