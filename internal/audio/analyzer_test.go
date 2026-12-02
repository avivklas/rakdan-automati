package audio

import (
	"bytes"
	"math"
	"testing"
	"time"

	"rakdan-automati/internal/dj"
)

func TestAnalyzerBPMAndCuePoints(t *testing.T) {
	analyzer := NewAnalyzer()

	cases := []struct {
		name        string
		bpm         float64
		introSec    float64
		buildSec    float64
		outroSec    float64
		durationSec float64
	}{
		{name: "122 BPM House", bpm: 122.0, introSec: 10, buildSec: 4, outroSec: 10, durationSec: 48},
		{name: "128 BPM Tech House", bpm: 128.0, introSec: 11, buildSec: 4, outroSec: 10, durationSec: 50},
		{name: "134 BPM Techno", bpm: 134.0, introSec: 9, buildSec: 4, outroSec: 10, durationSec: 46},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec := SynthTrackSpec{
				ID:          "test-" + tc.name,
				Title:       tc.name,
				Artist:      "Test",
				BPM:         tc.bpm,
				RootMIDI:    45,
				Minor:       true,
				DurationSec: tc.durationSec,
				IntroSec:    tc.introSec,
				BuildSec:    tc.buildSec,
				OutroSec:    tc.outroSec,
				EnergyLevel: 0.9,
			}
			buf := SynthesizeElectronicTrack(spec, DefaultSampleRate)
			meta := analyzer.Analyze(dj.PlaylistTrack{
				ID:     spec.ID,
				Title:  spec.Title,
				Artist: spec.Artist,
			}, buf)

			if math.Abs(meta.BPM-tc.bpm) > 1.5 {
				t.Errorf("BPM detection inaccurate: got %.2f, want %.2f (±1.5)", meta.BPM, tc.bpm)
			}

			// OptimalCueIn must skip the quiet ambient intro.
			minCueIn := time.Duration((tc.introSec - 1) * float64(time.Second))
			maxCueIn := time.Duration((tc.introSec + tc.buildSec + 3) * float64(time.Second))
			if meta.OptimalCueIn < minCueIn || meta.OptimalCueIn > maxCueIn {
				t.Errorf("OptimalCueIn=%v outside expected drop entry [%v, %v]", meta.OptimalCueIn, minCueIn, maxCueIn)
			}

			// OptimalCueOut must exit before the quiet outro drop-off.
			maxCueOut := time.Duration((tc.durationSec - tc.outroSec + 3) * float64(time.Second))
			minCueOut := time.Duration((tc.durationSec - tc.outroSec - 4) * float64(time.Second))
			if meta.OptimalCueOut < minCueOut || meta.OptimalCueOut > maxCueOut {
				t.Errorf("OptimalCueOut=%v outside expected pre-outro exit [%v, %v]", meta.OptimalCueOut, minCueOut, maxCueOut)
			}

			if len(meta.EnergyCurve) == 0 {
				t.Errorf("expected non-empty EnergyCurve")
			}
			for i, v := range meta.EnergyCurve {
				if v < 0 || v > 1.001 {
					t.Errorf("EnergyCurve[%d]=%f out of [0, 1]", i, v)
				}
			}
			if len(meta.Segments) < 2 {
				t.Errorf("expected multiple structural segments, got %d", len(meta.Segments))
			}
			if meta.Key == "" {
				t.Errorf("expected Camelot Key to be detected")
			}
		})
	}
}

func TestThreeBandEQUnityAndBassSwap(t *testing.T) {
	eq := NewThreeBandEQ(DefaultSampleRate)
	unity := dj.EQBandLevels{Low: 1, Mid: 1, High: 1}
	for i := 0; i < 2048; i++ {
		inL := float32(math.Sin(2.0 * math.Pi * 440.0 * float64(i) / DefaultSampleRate))
		inR := float32(math.Cos(2.0 * math.Pi * 120.0 * float64(i) / DefaultSampleRate))
		outL, outR := eq.Process(inL, inR, unity)
		if math.Abs(float64(outL-inL)) > 1e-4 || math.Abs(float64(outR-inR)) > 1e-4 {
			t.Fatalf("unity EQ did not reconstruct flat signal at sample %d: got (%f,%f) want (%f,%f)", i, outL, outR, inL, inR)
		}
	}

	// Verify midpoint bass swap behavior.
	outStart, inStart := ComputeBassSwapEQ(0.1)
	outMid, inMid := ComputeBassSwapEQ(0.5)
	outEnd, inEnd := ComputeBassSwapEQ(0.9)

	if outStart.Low < 0.9 || inStart.Low > 0.1 {
		t.Errorf("expected outgoing bass dominant early in mix: out=%+v in=%+v", outStart, inStart)
	}
	if math.Abs(outMid.Low-inMid.Low) > 0.05 {
		t.Errorf("expected balanced bass crossover at midpoint: out=%+v in=%+v", outMid, inMid)
	}
	if outEnd.Low > 0.1 || inEnd.Low < 0.9 {
		t.Errorf("expected incoming bass dominant late in mix: out=%+v in=%+v", outEnd, inEnd)
	}
}

func TestAudioMixerBeatmatchedTransition(t *testing.T) {
	analyzer := NewAnalyzer()

	specA := SynthTrackSpec{
		ID: "track-a", Title: "Track A", Artist: "DJ", BPM: 122, RootMIDI: 45, Minor: true,
		DurationSec: 32, IntroSec: 4, BuildSec: 2, OutroSec: 6, EnergyLevel: 0.9,
	}
	specB := SynthTrackSpec{
		ID: "track-b", Title: "Track B", Artist: "DJ", BPM: 128, RootMIDI: 52, Minor: true,
		DurationSec: 32, IntroSec: 4, BuildSec: 2, OutroSec: 6, EnergyLevel: 0.9,
	}
	bufA := SynthesizeElectronicTrack(specA, DefaultSampleRate)
	bufB := SynthesizeElectronicTrack(specB, DefaultSampleRate)

	metaA := analyzer.Analyze(dj.PlaylistTrack{ID: "track-a", Title: "Track A"}, bufA)
	metaB := analyzer.Analyze(dj.PlaylistTrack{ID: "track-b", Title: "Track B"}, bufB)

	sink := NewClockedNullSink(DefaultSampleRate, DefaultChannels, true)
	mixer := NewAudioMixer(DefaultSampleRate, sink)

	mixer.LoadDeck(dj.DeckA, metaA, bufA, metaA.OptimalCueIn, true)
	mixer.LoadDeck(dj.DeckB, metaB, bufB, metaB.OptimalCueIn, false)

	plan := dj.MixPlan{
		OutgoingTrackID: metaA.ID,
		IncomingTrackID: metaB.ID,
		OutgoingDeck:    dj.DeckA,
		IncomingDeck:    dj.DeckB,
		TriggerTime:     metaA.OptimalCueIn + 1*time.Second,
		IncomingStart:   metaB.OptimalCueIn,
		TargetBPM:       metaA.BPM,
		TransitionBars:  2, // 8 beats (~3.8s)
	}
	mixer.ArmMixPlan(&plan)

	sawMixing := false
	sawBPMMatched := false
	sawCompleted := false

	// Render up to 12 seconds of audio in 512-frame blocks.
	maxBlocks := (12 * DefaultSampleRate) / mixerBlockFrames
	for i := 0; i < maxBlocks; i++ {
		block := mixer.RenderBlock(mixerBlockFrames)
		if len(block) != mixerBlockFrames*2 {
			t.Fatalf("unexpected block size %d", len(block))
		}
		tel := mixer.Telemetry()
		if tel.State == dj.StateMixing {
			sawMixing = true
			if math.Abs(tel.DeckA.EffectiveBPM-tel.DeckB.EffectiveBPM) <= 0.3 {
				sawBPMMatched = true
			}
		}
		if sawMixing && tel.State == dj.StatePlaying && tel.ActiveDeck == dj.DeckB {
			sawCompleted = true
			break
		}
	}

	if !sawMixing {
		t.Fatalf("expected mixer to trigger automated transition at TriggerTime")
	}
	if !sawBPMMatched {
		t.Errorf("expected Deck A and Deck B effective BPMs to be beatmatched during transition")
	}
	if !sawCompleted {
		t.Fatalf("expected transition to complete and flip ActiveDeck to Deck B")
	}
}

func TestWAVRoundTrip(t *testing.T) {
	orig := NewBuffer(DefaultSampleRate, 2, 1024)
	for i := 0; i < 1024; i++ {
		orig.Samples[i*2] = float32(0.5 * math.Sin(float64(i)*0.1))
		orig.Samples[i*2+1] = float32(0.4 * math.Cos(float64(i)*0.1))
	}
	var b bytes.Buffer
	if err := orig.WriteWAV(&b); err != nil {
		t.Fatalf("WriteWAV failed: %v", err)
	}
	decoded, err := ReadWAV(&b)
	if err != nil {
		t.Fatalf("ReadWAV failed: %v", err)
	}
	if decoded.NumFrames() != orig.NumFrames() || decoded.SampleRate != orig.SampleRate {
		t.Fatalf("WAV metadata mismatch: got %d frames @ %dHz", decoded.NumFrames(), decoded.SampleRate)
	}
	for i := range orig.Samples {
		if math.Abs(float64(orig.Samples[i]-decoded.Samples[i])) > 1e-3 {
			t.Fatalf("sample %d mismatch: orig=%f decoded=%f", i, orig.Samples[i], decoded.Samples[i])
		}
	}
}

func TestAudioMixerMasterVolumeAndMute(t *testing.T) {
	buf := NewBuffer(DefaultSampleRate, 2, DefaultSampleRate*2)
	for i := 0; i < buf.NumFrames(); i++ {
		v := float32(0.5 * math.Sin(2.0*math.Pi*440.0*float64(i)/DefaultSampleRate))
		buf.Samples[i*2] = v
		buf.Samples[i*2+1] = v
	}

	mixer := NewAudioMixer(DefaultSampleRate, NewClockedNullSink(DefaultSampleRate, 2, true))
	mixer.LoadDeck(dj.DeckA, dj.TrackMetadata{ID: "tone", BPM: 120, Duration: 2 * time.Second}, buf, 0, true)

	// Full volume should produce non-zero master RMS.
	mixer.SetMasterVolume(1.0)
	for i := 0; i < 10; i++ {
		mixer.RenderBlock(mixerBlockFrames)
	}
	fullRMS := mixer.Telemetry().MasterRMS
	if fullRMS < 0.2 {
		t.Fatalf("expected audible RMS at volume 1.0, got %f", fullRMS)
	}

	// Muting should smoothly slew master RMS down to silence while preserving saved volume.
	mixer.SetMuted(true)
	for i := 0; i < 12; i++ {
		mixer.RenderBlock(mixerBlockFrames)
	}
	tel := mixer.Telemetry()
	if !tel.Muted || tel.MasterVolume != 1.0 || tel.MasterRMS > 0.005 {
		t.Fatalf("expected silent muted telemetry with preserved volume=1.0, got %+v", tel)
	}
}
