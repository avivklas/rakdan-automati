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

// synthesizeVocalIntroTrack creates a track with a LOUD beatless vocal/melody intro (no kick/drums),
// a full 4-on-the-floor beat drop section, and a LOUD beatless vocal/melody outro.
func synthesizeVocalIntroTrack(bpm, vocalIntroSec, dropSec, vocalOutroSec float64, sampleRate int) *Buffer {
	totalSec := vocalIntroSec + dropSec + vocalOutroSec
	totalFrames := int(math.Round(totalSec * float64(sampleRate)))
	buf := NewBuffer(sampleRate, 2, totalFrames)
	sr := float64(sampleRate)
	beatSec := 60.0 / bpm
	dropEnd := vocalIntroSec + dropSec

	// Vocal-range harmonic cluster (440 Hz, 554 Hz, 659 Hz, 880 Hz, 1320 Hz).
	melFreqs := [5]float64{440.0, 554.37, 659.25, 880.0, 1318.5}

	for i := 0; i < totalFrames; i++ {
		t := float64(i) / sr
		beatPos := t / beatSec
		beatFrac := beatPos - math.Floor(beatPos)
		tInBeat := beatFrac * beatSec

		// Strong vocal/melody present throughout the entire track (including intro and outro!).
		vibPhase := 0.6 * math.Sin(2.0*math.Pi*5.5*t)
		var mel float64
		for idx, f := range melFreqs {
			w := 0.28 / float64(idx+1)
			mel += math.Sin(2.0*math.Pi*f*t+vibPhase) * w
		}
		// Gentle phrasing swell on vocal/melody without low-end kick transients.
		mel *= 0.85 + 0.15*math.Sin(2.0*math.Pi*0.5*t)

		var kick, bass float64
		if t >= vocalIntroSec && t < dropEnd {
			// Punchy 4-on-the-floor kick + sub-bass ONLY in the beat drop section.
			if tInBeat < 0.18 {
				env := math.Exp(-tInBeat * 22.0)
				phase := 2.0 * math.Pi * (48.0*tInBeat + (110.0/38.0)*(1.0-math.Exp(-38.0*tInBeat)))
				kick = math.Sin(phase) * env * 0.72
			}
			sidechain := math.Min(1.0, tInBeat/0.09)
			bass = math.Sin(2.0*math.Pi*55.0*t) * sidechain * 0.30
		}

		// Keep vocal/melody loud (~80% of peak RMS) so energy-only conservative cue-in triggers early.
		s := float32(math.Tanh((mel*1.35 + kick + bass) * 0.65))
		buf.Samples[i*2] = s
		buf.Samples[i*2+1] = s
	}
	return buf
}

func TestAnalyzerKeepTheBeatSkipsLoudVocalNoBeatIntroAndOutro(t *testing.T) {
	analyzer := NewAnalyzer()
	buf := synthesizeVocalIntroTrack(124.0, 14.0, 24.0, 12.0, DefaultSampleRate)
	meta := analyzer.Analyze(dj.PlaylistTrack{ID: "vocal-1", Title: "Vocal Intro Club"}, buf)

	if !meta.HasBeat {
		t.Fatalf("expected HasBeat=true for track with 24s beat drop")
	}
	if len(meta.BeatCurve) == 0 || len(meta.MelodyCurve) == 0 {
		t.Fatalf("expected non-empty BeatCurve and MelodyCurve")
	}

	// Conservative (energy-only) cues early because the vocal intro is loud.
	if meta.OptimalCueIn > 6*time.Second {
		t.Errorf("expected conservative OptimalCueIn to cue early on loud vocal intro, got %v", meta.OptimalCueIn)
	}

	// Keep-the-beat MUST skip the 14s beatless vocal intro and start where the beat starts.
	if meta.BeatCueIn < 13*time.Second || meta.BeatCueIn > 15500*time.Millisecond {
		t.Errorf("BeatCueIn=%v should start right where beat starts (~14s), never in no-beat vocal intro", meta.BeatCueIn)
	}

	// Keep-the-beat MUST exit before the 12s beatless vocal outro starts at 38s.
	if meta.BeatCueOut < 36*time.Second || meta.BeatCueOut > 40*time.Second {
		t.Errorf("BeatCueOut=%v should exit around end of beat (~38s), before beatless vocal outro", meta.BeatCueOut)
	}

	// Mashup MelodyCueIn must detect the vocal intro leading into BeatCueIn.
	if meta.MelodyCueIn > 3*time.Second {
		t.Errorf("expected MelodyCueIn near start of vocal intro (<=3s), got %v", meta.MelodyCueIn)
	}
	if meta.BeatCueIn-meta.MelodyCueIn < 10*time.Second {
		t.Errorf("expected >=10s vocal/melody lead-in before BeatCueIn, got BeatCueIn=%v MelodyCueIn=%v", meta.BeatCueIn, meta.MelodyCueIn)
	}
}

func TestAnalyzerBeatStartsAtBuildAndAmbientFallback(t *testing.T) {
	analyzer := NewAnalyzer()

	// 1. Standard electronic track: 0-10s beatless pad, 10-14s kick build, 14-38s full drop, 38-48s outro.
	spec := SynthTrackSpec{
		ID: "club-1", Title: "Club Build", Artist: "DJ", BPM: 126, RootMIDI: 45, Minor: true,
		DurationSec: 48, IntroSec: 10, BuildSec: 4, OutroSec: 10, EnergyLevel: 0.9,
	}
	clubBuf := SynthesizeElectronicTrack(spec, DefaultSampleRate)
	clubMeta := analyzer.Analyze(dj.PlaylistTrack{ID: spec.ID, Title: spec.Title}, clubBuf)

	if !clubMeta.HasBeat {
		t.Fatalf("expected HasBeat=true on club track")
	}
	if clubMeta.BeatCueIn < 9*time.Second || clubMeta.BeatCueIn > 12*time.Second {
		t.Errorf("expected BeatCueIn right where kick starts (~10s), got %v", clubMeta.BeatCueIn)
	}
	if clubMeta.BeatCueOut < 36*time.Second || clubMeta.BeatCueOut > 40*time.Second {
		t.Errorf("expected BeatCueOut near end of drop (~38s), got %v", clubMeta.BeatCueOut)
	}

	// 2. Pure ambient pad track with ZERO beat -> graceful fallback.
	ambBuf := synthesizeVocalIntroTrack(120.0, 20.0, 0.0, 10.0, DefaultSampleRate)
	ambMeta := analyzer.Analyze(dj.PlaylistTrack{ID: "amb-1", Title: "Pure Ambient"}, ambBuf)
	if ambMeta.HasBeat {
		t.Errorf("expected HasBeat=false on pure beatless ambient/vocal track, got BeatCueIn=%v", ambMeta.BeatCueIn)
	}
	if ambMeta.CueInForStrategy(dj.StrategyKeepTheBeat) != ambMeta.OptimalCueIn {
		t.Errorf("expected beatless track to fall back to OptimalCueIn (%v), got %v",
			ambMeta.OptimalCueIn, ambMeta.CueInForStrategy(dj.StrategyKeepTheBeat))
	}
}

func TestMashupEQCurveAndContinuity(t *testing.T) {
	const swap = 0.88

	// Endpoints must match unity/silence cleanly (zero pop).
	out0, in0 := ComputeMashupEQ(0.0, swap)
	if out0.Low != 1 || out0.Mid != 1 || out0.High != 1 || in0.Low != 0 || in0.Mid != 0 || in0.High != 0 {
		t.Fatalf("unexpected Mashup EQ at p=0: out=%+v in=%+v", out0, in0)
	}
	out1, in1 := ComputeMashupEQ(1.0, swap)
	if out1.Low != 0 || out1.Mid != 0 || out1.High != 0 || in1.Low != 1 || in1.Mid != 1 || in1.High != 1 {
		t.Fatalf("unexpected Mashup EQ at p=1: out=%+v in=%+v", out1, in1)
	}

	// During locked mashup hold (before sharp shift): outgoing holds full beat (Low=1) with deeply
	// carved mids and tightened highs, while incoming cuts bass (Low=0) and brings voice/melody & highs on top.
	outMash, inMash := ComputeMashupEQ(0.45, swap)
	if outMash.Low < 0.99 {
		t.Errorf("expected outgoing beat (Low) full during mashup hold, got %+v", outMash)
	}
	if outMash.Mid > 0.15 || outMash.High > 0.45 {
		t.Errorf("expected outgoing Mid deeply carved and High tightened during mashup hold, got %+v", outMash)
	}
	if inMash.Low != 0 {
		t.Errorf("expected incoming bass strictly muted during mashup hold, got %+v", inMash)
	}
	if inMash.Mid < 1.10 || inMash.High < 0.88 {
		t.Errorf("expected incoming voice/melody (Mid) & highs prominent during mashup hold, got %+v", inMash)
	}

	// Just before the sharp shift (swap - 0.02): still cleanly locked in mashup hold (no premature mushy fade).
	outPre, inPre := ComputeMashupEQ(swap-0.02, swap)
	if outPre.Low < 0.99 || inPre.Low != 0 {
		t.Errorf("expected mashup hold right up to sharp shift at p=%.2f, got out=%+v in=%+v", swap-0.02, outPre, inPre)
	}

	// At beatSwapProgress: balanced bass crossover mid-shift.
	outSwap, inSwap := ComputeMashupEQ(swap, swap)
	if math.Abs(outSwap.Low-inSwap.Low) > 0.05 {
		t.Errorf("expected balanced beat swap at progress=%.2f, got out=%+v in=%+v", swap, outSwap, inSwap)
	}

	// Immediately after the sharp shift (swap + 0.02): outgoing is completely cut across all bands
	// while incoming beat, mids, and highs are kicked straight to full unity.
	outPost, inPost := ComputeMashupEQ(swap+0.02, swap)
	if outPost.Low != 0 || outPost.Mid != 0 || outPost.High != 0 {
		t.Errorf("expected outgoing completely cut right after sharp shift, got %+v", outPost)
	}
	if inPost.Low < 0.99 || inPost.Mid < 0.99 || inPost.High < 0.99 {
		t.Errorf("expected incoming full unity right after sharp shift, got %+v", inPost)
	}

	// Verify C0 continuity across 1000 steps (click-free sharp cosine shift).
	prevOut, prevIn := ComputeMashupEQ(0, swap)
	for i := 1; i <= 1000; i++ {
		p := float64(i) / 1000.0
		curOut, curIn := ComputeMashupEQ(p, swap)
		for _, d := range []float64{
			math.Abs(curOut.Low - prevOut.Low),
			math.Abs(curOut.Mid - prevOut.Mid),
			math.Abs(curOut.High - prevOut.High),
			math.Abs(curIn.Low - prevIn.Low),
			math.Abs(curIn.Mid - prevIn.Mid),
			math.Abs(curIn.High - prevIn.High),
		} {
			if d > 0.06 {
				t.Fatalf("discontinuity in Mashup EQ at p=%.3f (delta=%.4f): prevOut=%+v curOut=%+v prevIn=%+v curIn=%+v",
					p, d, prevOut, curOut, prevIn, curIn)
			}
		}
		prevOut, prevIn = curOut, curIn
	}
}

func TestAudioMixerMashupAndKeepTheBeatTransitions(t *testing.T) {
	analyzer := NewAnalyzer()

	// Track A: driving club beat; Track B: loud 12s vocal intro followed by beat drop.
	bufA := SynthesizeElectronicTrack(SynthTrackSpec{
		ID: "track-a", Title: "Beat Driver", BPM: 124, RootMIDI: 45, Minor: true,
		DurationSec: 44, IntroSec: 4, BuildSec: 2, OutroSec: 6, EnergyLevel: 0.9,
	}, DefaultSampleRate)
	bufB := synthesizeVocalIntroTrack(124.0, 12.0, 24.0, 8.0, DefaultSampleRate)

	metaA := analyzer.Analyze(dj.PlaylistTrack{ID: "track-a", Title: "Beat Driver"}, bufA)
	metaB := analyzer.Analyze(dj.PlaylistTrack{ID: "track-b", Title: "Vocal Anthem"}, bufB)

	// 1. Test snappy Mashup transition: outgoing holds beat (Low=1) while incoming overlays melody (Low=0, Mid>1.0),
	// then a sharp aligned shift cuts outgoing completely and kicks incoming beat/highs to unity.
	t.Run("Mashup", func(t *testing.T) {
		mixer := NewAudioMixer(DefaultSampleRate, NewClockedNullSink(DefaultSampleRate, DefaultChannels, true))
		mixer.LoadDeck(dj.DeckA, metaA, bufA, metaA.CueInForStrategy(dj.StrategyMashup), true)
		mixer.LoadDeck(dj.DeckB, metaB, bufB, metaB.CueInForStrategy(dj.StrategyMashup), false)

		plan := dj.BuildMixPlanWithStrategy(dj.DeckA, metaA, metaB, dj.StrategyMashup)
		plan.TriggerTime = metaA.CueInForStrategy(dj.StrategyMashup) + 500*time.Millisecond
		plan.TransitionBars = 4 // keep test fast (~8.8s total with post-drop lock)
		plan.BeatSwapProgress = 0.88
		mixer.ArmMixPlan(&plan)

		sawVocalOverlay := false
		sawSharpDrop := false
		sawCompleted := false

		maxBlocks := (14 * DefaultSampleRate) / mixerBlockFrames
		for i := 0; i < maxBlocks; i++ {
			mixer.RenderBlock(mixerBlockFrames)
			tel := mixer.Telemetry()
			if tel.State == dj.StateMixing {
				if tel.MixProgress >= 0.30 && tel.MixProgress <= 0.70 {
					if tel.DeckA.EQ.Low >= 0.99 && tel.DeckA.EQ.Mid <= 0.20 && tel.DeckB.EQ.Low == 0 && tel.DeckB.EQ.Mid >= 1.05 {
						sawVocalOverlay = true
					}
				}
				if tel.MixProgress >= 0.92 {
					if tel.DeckA.EQ.Low == 0 && tel.DeckA.EQ.Mid == 0 && tel.DeckA.EQ.High == 0 &&
						tel.DeckB.EQ.Low >= 0.99 && tel.DeckB.EQ.Mid >= 0.99 && tel.DeckB.EQ.High >= 0.99 {
						sawSharpDrop = true
					}
				}
			}
			if sawVocalOverlay && tel.State == dj.StatePlaying && tel.ActiveDeck == dj.DeckB {
				sawCompleted = true
				break
			}
		}

		if !sawVocalOverlay {
			t.Errorf("expected Mashup vocal overlay stage (DeckA Low=1/Mid carved, DeckB Low=0/Mid>=1.05)")
		}
		if !sawSharpDrop {
			t.Errorf("expected Mashup sharp drop stage (DeckA 0/0/0, DeckB 1/1/1 after BeatSwapProgress)")
		}
		if !sawCompleted {
			t.Fatalf("expected Mashup transition to complete and activate Deck B")
		}
	})

	// 2. Test Keep-the-Beat transition & skip: Deck B must never start before BeatCueIn.
	t.Run("KeepTheBeat", func(t *testing.T) {
		mixer := NewAudioMixer(DefaultSampleRate, NewClockedNullSink(DefaultSampleRate, DefaultChannels, true))
		mixer.LoadDeck(dj.DeckA, metaA, bufA, metaA.CueInForStrategy(dj.StrategyKeepTheBeat), true)
		mixer.LoadDeck(dj.DeckB, metaB, bufB, metaB.CueInForStrategy(dj.StrategyKeepTheBeat), false)

		// Verify ForceSwapToStandby (Skip) lands on BeatCueIn (~12s), NOT conservative OptimalCueIn (~0-2s).
		newDeck, _, _, ok := mixer.ForceSwapToStandby()
		if !ok || newDeck != dj.DeckB {
			t.Fatalf("ForceSwapToStandby failed: ok=%v deck=%s", ok, newDeck)
		}
		tel := mixer.Telemetry()
		if tel.DeckB.Position < metaB.BeatCueIn-50*time.Millisecond {
			t.Fatalf("KeepTheBeat skip landed at %v before BeatCueIn %v (no-beat phase!)", tel.DeckB.Position, metaB.BeatCueIn)
		}
	})
}

func TestAnalyzerBeatDetectionHandlesLongTrackBPMDriftAndLoudWaveIntro(t *testing.T) {
	// Simulate a realistic 120-second track with:
	//  0..6s:    quiet ambient
	//  6..18s:   LOUD non-beat wave swell + single big sub/chord hit at 6s (RMS ~85%, ZERO repeating beat!)
	//  18..102s: real repeating beat with 0.6 BPM tempo drift (124.0 -> 124.6 BPM -> >0.4 beat drift!)
	//  102..120s: LOUD beatless vocal/pad wave outro (RMS ~85%, ZERO repeating beat!)
	const totalSec = 120.0
	sr := DefaultSampleRate
	totalFrames := int(totalSec * float64(sr))
	buf := NewBuffer(sr, 2, totalFrames)
	melFreqs := [4]float64{392.0, 493.88, 587.33, 783.99}

	beatPhase := 0.0
	for i := 0; i < totalFrames; i++ {
		t := float64(i) / float64(sr)
		// Slight live-drummer / master tempo drift across the beat section.
		instBPM := 124.0 + 0.6*(t/totalSec)
		beatPhase += (instBPM / 60.0) / float64(sr)
		beatFrac := beatPhase - math.Floor(beatPhase)
		tInBeat := beatFrac * (60.0 / instBPM)

		var mel, kick, bass float64
		switch {
		case t < 6.0:
			mel = 0.12 * math.Sin(2.0*math.Pi*440.0*t)
		case t < 18.0:
			// LOUD beatless wave + single big chord hit at t=6.0s (NOT a repeating beat!).
			for idx, f := range melFreqs {
				mel += math.Sin(2.0*math.Pi*f*t) * (0.35 / float64(idx+1))
			}
			if t >= 6.0 && t < 6.25 {
				// One isolated low boom at the start of the wave (must NOT fool repeating-beat detector!).
				tau := t - 6.0
				bass = math.Sin(2.0*math.Pi*65.0*tau) * math.Exp(-tau*14.0) * 0.85
			}
			mel *= 1.35
		case t < 102.0:
			// Real repeating 4-on-the-floor beat with tempo drift.
			for idx, f := range melFreqs {
				mel += math.Sin(2.0*math.Pi*f*t) * (0.25 / float64(idx+1))
			}
			if tInBeat < 0.18 {
				env := math.Exp(-tInBeat * 22.0)
				phase := 2.0 * math.Pi * (48.0*tInBeat + (110.0/38.0)*(1.0-math.Exp(-38.0*tInBeat)))
				kick = math.Sin(phase) * env * 0.80
			}
			bass = math.Sin(2.0*math.Pi*55.0*t) * math.Min(1.0, tInBeat/0.09) * 0.35
		default:
			// LOUD beatless wave outro.
			for idx, f := range melFreqs {
				mel += math.Sin(2.0*math.Pi*f*t) * (0.35 / float64(idx+1))
			}
			mel *= 1.35
		}

		s := float32(math.Tanh((mel + kick + bass) * 0.65))
		buf.Samples[i*2] = s
		buf.Samples[i*2+1] = s
	}

	analyzer := NewAnalyzer()
	meta := analyzer.Analyze(dj.PlaylistTrack{ID: "drift-1", Title: "Drifting Real Song"}, buf)

	if !meta.HasBeat {
		t.Fatalf("expected HasBeat=true on 120s track with real beat & 0.6 BPM drift")
	}
	// Conservative cues early on the loud wave at ~6s.
	if meta.OptimalCueIn > 9*time.Second {
		t.Errorf("expected conservative OptimalCueIn to cue on loud wave (~6s), got %v", meta.OptimalCueIn)
	}
	// Keep-the-beat MUST ignore the loud non-beat wave (6..18s) and land on the real beat at ~18s!
	if meta.BeatCueIn < 17*time.Second || meta.BeatCueIn > 19500*time.Millisecond {
		t.Errorf("BeatCueIn=%v should land on repeating beat (~18s), not on loud wave (6..18s)", meta.BeatCueIn)
	}
	// Keep-the-beat MUST exit at ~102s, before the loud beatless outro wave!
	if meta.BeatCueOut < 99*time.Second || meta.BeatCueOut > 105*time.Second {
		t.Errorf("BeatCueOut=%v should exit around end of beat (~102s), before beatless outro wave", meta.BeatCueOut)
	}
	// MelodyCueIn must detect the 6..18s loud melodic wave leading into BeatCueIn.
	if meta.MelodyCueIn > 8*time.Second {
		t.Errorf("expected MelodyCueIn near start of loud wave (<=8s), got %v", meta.MelodyCueIn)
	}
}

func TestAudioMixerHarmonicBeatTransitionLargeBPMGap(t *testing.T) {
	// 128 BPM outgoing -> 96 BPM incoming (-25% BPM gap) MUST align via 3:4 harmonic beat ratio
	// so neither deck suffers chipmunk/sludge pitch distortion!
	bufA := SynthesizeElectronicTrack(SynthTrackSpec{
		ID: "house-128", Title: "House 128", BPM: 128, RootMIDI: 45, Minor: true,
		DurationSec: 36, IntroSec: 4, BuildSec: 2, OutroSec: 4, EnergyLevel: 0.9,
	}, DefaultSampleRate)
	bufB := SynthesizeElectronicTrack(SynthTrackSpec{
		ID: "hiphop-96", Title: "HipHop 96", BPM: 96, RootMIDI: 48, Minor: true,
		DurationSec: 36, IntroSec: 4, BuildSec: 2, OutroSec: 4, EnergyLevel: 0.9,
	}, DefaultSampleRate)

	metaA := dj.TrackMetadata{ID: "house-128", Title: "House 128", BPM: 128, Duration: 36 * time.Second, OptimalCueIn: 6 * time.Second, OptimalCueOut: 32 * time.Second, BeatCueIn: 6 * time.Second, BeatCueOut: 32 * time.Second, HasBeat: true}
	metaB := dj.TrackMetadata{ID: "hiphop-96", Title: "HipHop 96", BPM: 96, Duration: 36 * time.Second, OptimalCueIn: 6 * time.Second, OptimalCueOut: 32 * time.Second, BeatCueIn: 6 * time.Second, BeatCueOut: 32 * time.Second, HasBeat: true}

	plan := dj.BuildMixPlanWithStrategy(dj.DeckA, metaA, metaB, dj.StrategyKeepTheBeat)
	if plan.BeatRatioIn != 3 || plan.BeatRatioOut != 4 {
		t.Fatalf("expected 3:4 harmonic ratio for 128->96 BPM, got %d:%d", plan.BeatRatioIn, plan.BeatRatioOut)
	}
	plan.TriggerTime = 7 * time.Second
	plan.TransitionBars = 4

	mixer := NewAudioMixer(DefaultSampleRate, NewClockedNullSink(DefaultSampleRate, DefaultChannels, true))
	mixer.LoadDeck(dj.DeckA, metaA, bufA, metaA.BeatCueIn, true)
	mixer.LoadDeck(dj.DeckB, metaB, bufB, metaB.BeatCueIn, false)
	mixer.ArmMixPlan(&plan)

	sawHarmonicSync := false
	sawCompleted := false
	maxBlocks := (12 * DefaultSampleRate) / mixerBlockFrames
	for i := 0; i < maxBlocks; i++ {
		mixer.RenderBlock(mixerBlockFrames)
		tel := mixer.Telemetry()
		if tel.State == dj.StateMixing {
			// Neither deck should stretch wildly! Both should stay right around 1.0 (±5%).
			if tel.DeckA.TempoRatio < 0.95 || tel.DeckA.TempoRatio > 1.05 ||
				tel.DeckB.TempoRatio < 0.95 || tel.DeckB.TempoRatio > 1.05 {
				t.Fatalf("unexpected severe pitch/tempo distortion during 3:4 harmonic mix: DeckA=%.3f DeckB=%.3f",
					tel.DeckA.TempoRatio, tel.DeckB.TempoRatio)
			}
			// Effective BPM ratio must stay locked at 3:4 (0.75).
			if tel.DeckA.EffectiveBPM > 0 {
				effRatio := tel.DeckB.EffectiveBPM / tel.DeckA.EffectiveBPM
				if math.Abs(effRatio-0.75) <= 0.02 {
					sawHarmonicSync = true
				}
			}
		}
		if sawHarmonicSync && tel.State == dj.StatePlaying && tel.ActiveDeck == dj.DeckB {
			sawCompleted = true
			break
		}
	}
	if !sawHarmonicSync {
		t.Fatalf("expected harmonic 3:4 effective BPM ratio (0.75) during transition")
	}
	if !sawCompleted {
		t.Fatalf("expected harmonic 3:4 transition to complete and promote Deck B")
	}
}

func makeSilentStereoBuf(durationSec float64, sampleRate int) *Buffer {
	frames := int(math.Round(durationSec * float64(sampleRate)))
	buf := NewBuffer(sampleRate, 2, frames)
	for i := 0; i < frames; i++ {
		v := float32(0.15 * math.Sin(2.0*math.Pi*220.0*float64(i)/float64(sampleRate)))
		buf.Samples[i*2] = v
		buf.Samples[i*2+1] = v
	}
	return buf
}

func TestAudioMixerTempoRateLimitNeverExceedsCapAndSettlesSmoothly(t *testing.T) {
	// Worst-case manual TriggerMixNow on a large +10% BPM gap (120 -> 132 BPM) with ZERO pre-ramp:
	// Pitch/tempo slew MUST NEVER exceed dj.MaxTempoSlewPerSec before, during, across transition end,
	// or during post-transition settle, and Deck B must eventually glide smoothly all the way to 1.000.
	bufA := makeSilentStereoBuf(80, DefaultSampleRate)
	bufB := makeSilentStereoBuf(80, DefaultSampleRate)

	melHigh := make([]float64, 80)
	for i := range melHigh {
		melHigh[i] = 0.85
	}
	metaA := dj.TrackMetadata{
		ID: "a-120", BPM: 120.0, Duration: 80 * time.Second,
		OptimalCueIn: 4 * time.Second, OptimalCueOut: 72 * time.Second,
		MelodyCurve: melHigh,
	}
	metaB := dj.TrackMetadata{
		ID: "b-132", BPM: 132.0, Duration: 80 * time.Second,
		OptimalCueIn: 4 * time.Second, OptimalCueOut: 72 * time.Second,
		MelodyCurve: melHigh,
	}

	mixer := NewAudioMixer(DefaultSampleRate, NewClockedNullSink(DefaultSampleRate, DefaultChannels, true))
	mixer.LoadDeck(dj.DeckA, metaA, bufA, 4*time.Second, true)
	mixer.LoadDeck(dj.DeckB, metaB, bufB, 4*time.Second, false)

	plan := dj.MixPlan{
		OutgoingTrackID: metaA.ID,
		IncomingTrackID: metaB.ID,
		OutgoingDeck:    dj.DeckA,
		IncomingDeck:    dj.DeckB,
		Strategy:        dj.StrategyConservative,
		TriggerTime:     40 * time.Second,
		IncomingStart:   4 * time.Second,
		TargetBPM:       120.0,
		TransitionBars:  4, // snappy 4-bar (~8s) transition
	}
	mixer.ArmMixPlan(&plan)
	if !mixer.TriggerMixNow() {
		t.Fatalf("TriggerMixNow failed")
	}

	blockDt := float64(mixerBlockFrames) / float64(DefaultSampleRate)
	prevRatioA := mixer.deckA.tempoRatio
	prevRatioB := mixer.deckB.tempoRatio

	sawMixing := false
	sawCompleted := false
	ratioAtComplete := 0.0

	// Render 70 seconds total (~8s transition + ~62s post-transition settle at vocal-safe 0.16%/s).
	totalBlocks := (70 * DefaultSampleRate) / mixerBlockFrames
	for i := 0; i < totalBlocks; i++ {
		mixer.RenderBlock(mixerBlockFrames)
		tel := mixer.Telemetry()

		curA := mixer.deckA.tempoRatio
		curB := mixer.deckB.tempoRatio

		if tel.State == dj.StateMixing {
			sawMixing = true
			// Both decks MUST stay beatmatched throughout the transition.
			if math.Abs(tel.DeckA.EffectiveBPM-tel.DeckB.EffectiveBPM) > 0.25 {
				t.Fatalf("block %d: decks drifted out of sync during rate-limited mix: A=%.2f B=%.2f",
					i, tel.DeckA.EffectiveBPM, tel.DeckB.EffectiveBPM)
			}
			// Check instantaneous slew rate on both playing decks.
			rateA := math.Abs(math.Log(curA/prevRatioA)) / blockDt
			rateB := math.Abs(math.Log(curB/prevRatioB)) / blockDt
			if rateA > dj.MaxTempoSlewPerSec*1.03 || rateB > dj.MaxTempoSlewPerSec*1.03 {
				t.Fatalf("block %d: tempo slew exceeded MaxTempoSlewPerSec (%.5f/s): rateA=%.5f/s rateB=%.5f/s",
					i, dj.MaxTempoSlewPerSec, rateA, rateB)
			}
			// With prominent vocals (MelodyCurve=0.85), slew must stay at MelodyTempoSlewPerSec!
			if rateB > dj.MelodyTempoSlewPerSec*1.05 {
				t.Fatalf("block %d: vocal transition slew %.5f/s exceeded MelodyTempoSlewPerSec (%.5f/s)",
					i, rateB, dj.MelodyTempoSlewPerSec)
			}
		} else if sawMixing && !sawCompleted {
			sawCompleted = true
			ratioAtComplete = curB
			// Must NOT snap to 1.0 at transition completion!
			jumpB := math.Abs(math.Log(curB/prevRatioB)) / blockDt
			if jumpB > dj.MaxTempoSlewPerSec*1.05 {
				t.Fatalf("block %d: tempo snapped across finishTransitionLocked: prev=%.5f cur=%.5f (rate=%.5f/s)",
					i, prevRatioB, curB, jumpB)
			}
			if curB >= 0.98 {
				t.Fatalf("expected Deck B to still be settling smoothly after short 4-bar 10%% jump, got ratio=%.4f", curB)
			}
		} else if sawCompleted {
			// Post-transition settle must also strictly obey the vocal-safe rate limit!
			rateB := math.Abs(math.Log(curB/prevRatioB)) / blockDt
			if rateB > dj.MelodyTempoSlewPerSec*1.05 {
				t.Fatalf("block %d: post-transition settle slew %.5f/s exceeded MelodyTempoSlewPerSec (%.5f/s)",
					i, rateB, dj.MelodyTempoSlewPerSec)
			}
		}

		prevRatioA = curA
		prevRatioB = curB
	}

	if !sawMixing || !sawCompleted {
		t.Fatalf("expected transition to run and complete (sawMixing=%v sawCompleted=%v)", sawMixing, sawCompleted)
	}
	// After 62s of vocal-safe settling (62 * 0.16% = ~9.9%), Deck B must have arrived cleanly at 1.000!
	if math.Abs(mixer.deckB.tempoRatio-1.0) > 0.005 {
		t.Fatalf("expected Deck B to settle smoothly back to 1.000 (from %.4f at finish), got %.4f",
			ratioAtComplete, mixer.deckB.tempoRatio)
	}
}

func TestAudioMixerMelodyAwareSlewIsSlowerDuringVocals(t *testing.T) {
	runShift := func(melVal float64) float64 {
		bufA := makeSilentStereoBuf(30, DefaultSampleRate)
		bufB := makeSilentStereoBuf(30, DefaultSampleRate)
		mel := make([]float64, 30)
		for i := range mel {
			mel[i] = melVal
		}
		metaA := dj.TrackMetadata{ID: "a", BPM: 120, Duration: 30 * time.Second, MelodyCurve: mel}
		metaB := dj.TrackMetadata{ID: "b", BPM: 130, Duration: 30 * time.Second, MelodyCurve: mel}

		mixer := NewAudioMixer(DefaultSampleRate, NewClockedNullSink(DefaultSampleRate, DefaultChannels, true))
		mixer.LoadDeck(dj.DeckA, metaA, bufA, 2*time.Second, true)
		mixer.LoadDeck(dj.DeckB, metaB, bufB, 2*time.Second, false)
		plan := dj.MixPlan{
			OutgoingTrackID: "a", IncomingTrackID: "b",
			OutgoingDeck: dj.DeckA, IncomingDeck: dj.DeckB,
			Strategy: dj.StrategyKeepTheBeat, TriggerTime: 20 * time.Second,
			IncomingStart: 2 * time.Second, TargetBPM: 120, TransitionBars: 4,
		}
		mixer.ArmMixPlan(&plan)
		mixer.TriggerMixNow()

		startRatio := mixer.deckB.tempoRatio
		// Render 4 seconds of active transition.
		blocks := (4 * DefaultSampleRate) / mixerBlockFrames
		for i := 0; i < blocks; i++ {
			mixer.RenderBlock(mixerBlockFrames)
		}
		endRatio := mixer.deckB.tempoRatio
		return math.Abs(math.Log(endRatio/startRatio)) / 4.0
	}

	drumRate := runShift(0.0)
	vocalRate := runShift(0.95)

	if math.Abs(drumRate-dj.MaxTempoSlewPerSec) > 0.0003 {
		t.Errorf("expected pure-drum slew rate near MaxTempoSlewPerSec (%.5f/s), got %.5f/s", dj.MaxTempoSlewPerSec, drumRate)
	}
	if math.Abs(vocalRate-dj.MelodyTempoSlewPerSec) > 0.0003 {
		t.Errorf("expected strong-vocal slew rate near MelodyTempoSlewPerSec (%.5f/s), got %.5f/s", dj.MelodyTempoSlewPerSec, vocalRate)
	}
	if vocalRate >= drumRate {
		t.Errorf("expected vocal slew rate (%.5f/s) to be strictly slower than drum-only slew rate (%.5f/s)", vocalRate, drumRate)
	}
}

func TestAudioMixerPreRampAlignsBeforeSnappyTransition(t *testing.T) {
	// 122 -> 128 BPM (+4.9%) with 36s of runway before TriggerTime (PreRampLeadDuration ≈ 31s):
	// Deck A stays at 1.000 early in the track, then glides imperceptibly inside the lead window
	// so Deck B enters virtually at 1.000x natural pitch when the snappy mix starts!
	bufA := makeSilentStereoBuf(70, DefaultSampleRate)
	bufB := makeSilentStereoBuf(70, DefaultSampleRate)

	mel := make([]float64, 70)
	for i := range mel {
		mel[i] = 0.20 // light melody -> ~0.27%/s slew
	}
	metaA := dj.TrackMetadata{ID: "a-122", BPM: 122.0, Duration: 70 * time.Second, MelodyCurve: mel}
	metaB := dj.TrackMetadata{ID: "b-128", BPM: 128.0, Duration: 70 * time.Second, MelodyCurve: mel}

	mixer := NewAudioMixer(DefaultSampleRate, NewClockedNullSink(DefaultSampleRate, DefaultChannels, true))
	mixer.LoadDeck(dj.DeckA, metaA, bufA, 4*time.Second, true)
	mixer.LoadDeck(dj.DeckB, metaB, bufB, 4*time.Second, false)

	plan := dj.MixPlan{
		OutgoingTrackID: metaA.ID,
		IncomingTrackID: metaB.ID,
		OutgoingDeck:    dj.DeckA,
		IncomingDeck:    dj.DeckB,
		Strategy:        dj.StrategyKeepTheBeat,
		TriggerTime:     40 * time.Second, // 36s runway from 4s (> ~31s pre-ramp lead)
		IncomingStart:   4 * time.Second,
		TargetBPM:       122.0,
		TransitionBars:  4,
	}
	mixer.ArmMixPlan(&plan)

	blockDt := float64(mixerBlockFrames) / float64(DefaultSampleRate)
	prevRatioA := mixer.deckA.tempoRatio
	stayedUnityEarly := true
	inEntryRatio := 0.0
	sawMixing := false
	sawCompleted := false

	totalBlocks := (55 * DefaultSampleRate) / mixerBlockFrames
	for i := 0; i < totalBlocks; i++ {
		mixer.RenderBlock(mixerBlockFrames)
		tel := mixer.Telemetry()
		curA := mixer.deckA.tempoRatio

		if !sawMixing {
			if tel.DeckA.Position < 7*time.Second && math.Abs(curA-1.0) > 1e-4 {
				stayedUnityEarly = false
			}
			rateA := math.Abs(math.Log(curA/prevRatioA)) / blockDt
			if rateA > dj.MaxTempoSlewPerSec*1.03 {
				t.Fatalf("pre-ramp block %d exceeded MaxTempoSlewPerSec: %.5f/s", i, rateA)
			}
		}
		if tel.State == dj.StateMixing && !sawMixing {
			sawMixing = true
			inEntryRatio = mixer.deckB.tempoRatio
		}
		if sawMixing && tel.State == dj.StatePlaying && tel.ActiveDeck == dj.DeckB {
			sawCompleted = true
			break
		}
		prevRatioA = curA
	}

	if !stayedUnityEarly {
		t.Errorf("expected Deck A to stay at pure 1.000x natural pitch well before pre-ramp lead window")
	}
	if !sawMixing || !sawCompleted {
		t.Fatalf("expected pre-ramped transition to trigger and complete (sawMixing=%v sawCompleted=%v)", sawMixing, sawCompleted)
	}
	// Because pre-ramp aligned 122 -> 128 BPM before TriggerTime, Deck B must enter right near 1.000x!
	if math.Abs(inEntryRatio-1.0) > 0.015 {
		t.Errorf("expected Deck B to enter near natural pitch (1.000 ±0.015) after pre-ramp, got %.4f", inEntryRatio)
	}
}

func TestAudioMixerMashupBeatExactDropUnderRateLimit(t *testing.T) {
	// Even with a +10% BPM gap (120 -> 132) triggered immediately (rate-limited tempo curve during mix),
	// Mashup's sharp drop at BeatSwapProgress MUST hit incoming's BeatCueIn accurately because
	// transition progress tracks exact musical outgoing beats!
	bufA := makeSilentStereoBuf(50, DefaultSampleRate)
	bufB := makeSilentStereoBuf(50, DefaultSampleRate)

	// Incoming has 4 bars of vocals before BeatCueIn (at 132 BPM, 16 beats = 7.2727s).
	inBeatSec := 60.0 / 132.0
	inBeatCueIn := time.Duration(24.0 * inBeatSec * float64(time.Second)) // beat 24 = 10.909s
	inMashStart := time.Duration(8.0 * inBeatSec * float64(time.Second))  // beat 8 = 3.636s (16 beats before BeatCueIn!)

	metaA := dj.TrackMetadata{ID: "a-mash", BPM: 120.0, Duration: 50 * time.Second, HasBeat: true}
	metaB := dj.TrackMetadata{
		ID: "b-mash", BPM: 132.0, Duration: 50 * time.Second,
		BeatCueIn: inBeatCueIn, MelodyCueIn: 0, HasBeat: true,
	}

	mixer := NewAudioMixer(DefaultSampleRate, NewClockedNullSink(DefaultSampleRate, DefaultChannels, true))
	mixer.LoadDeck(dj.DeckA, metaA, bufA, 4*time.Second, true) // exact beat 8 (phase 0) at 120 BPM
	mixer.LoadDeck(dj.DeckB, metaB, bufB, inBeatCueIn, false)

	plan := dj.MixPlan{
		OutgoingTrackID:  metaA.ID,
		IncomingTrackID:  metaB.ID,
		OutgoingDeck:     dj.DeckA,
		IncomingDeck:     dj.DeckB,
		Strategy:         dj.StrategyMashup,
		TriggerTime:      20 * time.Second,
		IncomingStart:    inMashStart,
		TargetBPM:        120.0,
		TransitionBars:   4,
		BeatSwapProgress: 0.889,
	}
	mixer.ArmMixPlan(&plan)
	if !mixer.TriggerMixNow() {
		t.Fatalf("TriggerMixNow failed")
	}

	var posAtSwap time.Duration
	crossedSwap := false
	maxBlocks := (15 * DefaultSampleRate) / mixerBlockFrames
	for i := 0; i < maxBlocks; i++ {
		mixer.RenderBlock(mixerBlockFrames)
		tel := mixer.Telemetry()
		if tel.State == dj.StateMixing && !crossedSwap && tel.MixProgress >= plan.BeatSwapProgress {
			crossedSwap = true
			posAtSwap = tel.DeckB.Position
			break
		}
	}
	if !crossedSwap {
		t.Fatalf("expected Mashup transition to reach BeatSwapProgress=%.3f", plan.BeatSwapProgress)
	}
	diff := posAtSwap - inBeatCueIn
	if diff < 0 {
		diff = -diff
	}
	if diff > 150*time.Millisecond {
		t.Errorf("Mashup drop under rate limit missed BeatCueIn: posAtSwap=%v want=%v (diff=%v)",
			posAtSwap, inBeatCueIn, diff)
	}
}

func TestAnalyzerBarDownbeatBeatGridAndVocalVsPercussionElements(t *testing.T) {
	// Synthesize a 36-second 120 BPM (0.5s/beat, 2.0s/bar) track whose Bar 1 Beat 1 starts at an
	// intentional 0.75s offset (so beat index 0 is NOT Bar 1 Beat 1 — BeatGrid[1] at 0.75s IS!).
	//   0.75..18.75s: 4-on-the-floor kick + loud broadband snare/clap on Beats 2 & 4 + 8th hi-hats + 1-bar bass chord shifts, ZERO vocals!
	//   18.75..32.75s: Same 4/4 drum groove + prominent center-panned tonal sung vocal lead!
	//   32.75..36.0s: Quiet outro.
	const (
		bpm      = 120.0
		beatSec  = 60.0 / bpm // 0.50s
		barStart = 0.75       // Intentional off-zero Bar 1 Beat 1 anchor!
		totalSec = 36.0
	)
	sr := DefaultSampleRate
	frames := int(totalSec * float64(sr))
	buf := NewBuffer(sr, 2, frames)

	var rng uint32 = 0xCAFEBABE
	nextNoise := func() float64 {
		rng ^= rng << 13
		rng ^= rng >> 17
		rng ^= rng << 5
		return (float64(rng)/float64(math.MaxUint32))*2.0 - 1.0
	}

	barRoots := [4]float64{110.0, 87.31, 130.81, 98.0} // Am - F - C - G chord root change every 4 beats (on Beat 1!)
	vocPartials := [6]float64{440.0, 880.0, 1320.0, 1760.0, 2200.0, 2640.0}

	for i := 0; i < frames; i++ {
		tSec := float64(i) / float64(sr)
		if tSec < barStart || tSec >= 32.75 {
			continue
		}
		relBeat := (tSec - barStart) / beatSec
		bIdx := int(math.Floor(relBeat))
		bFrac := relBeat - float64(bIdx)
		tInBeat := bFrac * beatSec
		beatInBar := bIdx % 4
		barIdx := bIdx / 4

		// Kick on every beat (slightly punchier on Beat 1).
		var kick float64
		if tInBeat < 0.16 {
			accent := 0.75
			if beatInBar == 0 {
				accent = 0.92
			}
			phase := 2.0 * math.Pi * (48.0*tInBeat + (110.0/38.0)*(1.0-math.Exp(-38.0*tInBeat)))
			kick = math.Sin(phase) * math.Exp(-tInBeat*22.0) * accent
		}

		// Loud broadband percussive snare/clap on Beats 2 & 4 (must NOT be misclassified as vocals!).
		var snare float64
		if (beatInBar == 1 || beatInBar == 3) && tInBeat < 0.045 {
			snare = nextNoise() * math.Exp(-tInBeat*58.0) * 0.65
		}

		// Crisp off-beat 8th hi-hat.
		var hat float64
		if bFrac >= 0.5 {
			tHat := (bFrac - 0.5) * beatSec
			if tHat < 0.05 {
				hat = nextNoise() * math.Exp(-tHat*65.0) * 0.22
			}
		}

		// Chord root changes strictly on Beat 1 of each 4-beat bar.
		rootHz := barRoots[barIdx%4]
		bass := math.Sin(2.0*math.Pi*rootHz*tSec) * math.Min(1.0, tInBeat/0.08) * 0.28

		// Tonal harmonic vocal lead ONLY in [18.75s .. 32.75s].
		var vocal float64
		if tSec >= 18.75 {
			vib := 0.45 * math.Sin(2.0*math.Pi*5.2*tSec)
			for pIdx, pf := range vocPartials {
				vocal += math.Sin(2.0*math.Pi*pf*tSec+vib) * (0.34 / float64(pIdx+1))
			}
		}

		sL := float32(TransparentSoftClip((kick + bass + snare + hat*0.85 + vocal) * 0.62))
		sR := float32(TransparentSoftClip((kick + bass + snare + hat*1.05 + vocal) * 0.62))
		buf.Samples[i*2] = sL
		buf.Samples[i*2+1] = sR
	}

	analyzer := NewAnalyzer()
	meta := analyzer.Analyze(dj.PlaylistTrack{ID: "bar-elem-test", Title: "Bar & Elements"}, buf)

	if math.Abs(meta.BPM-120.0) > 0.6 {
		t.Fatalf("expected high-precision BPM ~120.0, got %.2f", meta.BPM)
	}
	if len(meta.BeatGrid) < 50 {
		t.Fatalf("expected tracked BeatGrid with >=50 beats, got %d", len(meta.BeatGrid))
	}

	// Verify 4/4 Bar Downbeat ("The One") aligns with our true bar boundaries (0.75s + 2.0s*m), NOT Beats 2/3/4!
	// Check at t = 12.75s (exact Bar 7 Beat 1).
	_, beatPhase, beatInBar, _ := meta.BeatAndBarPhaseAt(12750 * time.Millisecond)
	barTimeErr := math.Min(beatPhase, 1.0-beatPhase) * 0.5
	if beatInBar != 0 || barTimeErr > 0.045 {
		t.Errorf("4/4 bar downbeat misaligned at true Bar 7 Beat 1 (12.75s): got beatInBar=%d beatPhase=%.3f (BarOffset=%v DownbeatIndex=%d)",
			beatInBar, beatPhase, meta.BarOffset, meta.DownbeatIndex)
	}

	// Verify element separation: drum+snare section [10..17s] must have LOW VocalCurve & HIGH RhythmCurve,
	// whereas vocal+drum section [20..31s] must have HIGH VocalCurve & HIGH RhythmCurve!
	sampleAvg := func(curve []float64, startSec, endSec float64) float64 {
		var sum float64
		const k = 10
		for i := 0; i < k; i++ {
			ts := startSec + (float64(i)+0.5)/float64(k)*(endSec-startSec)
			idx := int(math.Round((ts / totalSec) * float64(len(curve)-1)))
			if idx < 0 {
				idx = 0
			} else if idx >= len(curve) {
				idx = len(curve) - 1
			}
			sum += curve[idx]
		}
		return sum / float64(k)
	}

	drumVoc := sampleAvg(meta.VocalCurve, 10.0, 17.0)
	sungVoc := sampleAvg(meta.VocalCurve, 20.0, 31.0)
	drumRhy := sampleAvg(meta.RhythmCurve, 10.0, 17.0)
	sungRhy := sampleAvg(meta.RhythmCurve, 20.0, 31.0)

	if drumVoc > 0.30 {
		t.Errorf("expected low VocalCurve during pure drum/snare break [10..17s], got %.3f", drumVoc)
	}
	if sungVoc < 0.55 {
		t.Errorf("expected high VocalCurve during sung vocal section [20..31s], got %.3f", sungVoc)
	}
	if drumRhy < 0.45 || sungRhy < 0.45 {
		t.Errorf("expected strong RhythmCurve across both drum sections, got drumRhy=%.3f sungRhy=%.3f", drumRhy, sungRhy)
	}
}

func TestPartyDSPFilterDubEchoLimiterAutoGainAndPunchyMix(t *testing.T) {
	// 1. TransparentSoftClip must be 100% bit-transparent below ±0.88 and brickwall-safe at ±1.0.
	for _, x := range []float64{-0.85, -0.50, -0.12, 0.0, 0.35, 0.87} {
		if got := TransparentSoftClip(x); math.Abs(got-x) > 1e-12 {
			t.Fatalf("TransparentSoftClip(%.2f) distorted below knee: got %.9f", x, got)
		}
	}
	if got := TransparentSoftClip(2.5); got > 1.0 || got < 0.98 {
		t.Fatalf("TransparentSoftClip(2.5) expected smooth ceiling in [0.98, 1.0], got %.5f", got)
	}

	// 2. StereoDJFilter unity at pos=0, sub-bass cut in HPF (pos=+0.75), treble cut in LPF (pos=-0.75).
	measureFilterGain := func(freqHz, pos float64) float64 {
		flt := NewStereoDJFilter(DefaultSampleRate)
		var sumSqIn, sumSqOut float64
		const n = 4096
		for i := 0; i < n; i++ {
			s := float32(math.Sin(2.0 * math.Pi * freqHz * float64(i) / DefaultSampleRate))
			oL, _ := flt.Process(s, s, pos)
			if i >= n/2 {
				sumSqIn += float64(s * s)
				sumSqOut += float64(oL * oL)
			}
		}
		return math.Sqrt(sumSqOut / sumSqIn)
	}
	if g := measureFilterGain(440.0, 0.0); math.Abs(g-1.0) > 1e-5 {
		t.Errorf("expected flat unity gain (1.0) when DJ filter pos=0, got %.5f", g)
	}
	if gLowHPF, gHighHPF := measureFilterGain(65.0, 0.75), measureFilterGain(2800.0, 0.75); gLowHPF > 0.30 || gHighHPF < 0.85 {
		t.Errorf("expected HPF(0.75) to cut 65Hz (%.3f) while passing 2.8kHz (%.3f)", gLowHPF, gHighHPF)
	}
	if gLowLPF, gHighLPF := measureFilterGain(110.0, -0.75), measureFilterGain(7000.0, -0.75); gHighLPF > 0.25 || gLowLPF < 0.85 {
		t.Errorf("expected LPF(-0.75) to cut 7kHz (%.3f) while passing 110Hz (%.3f)", gHighLPF, gLowLPF)
	}

	// 3. StereoDubEcho produces tempo-synced repeats that ring out naturally after send drops to 0.
	echo := NewStereoDubEcho(DefaultSampleRate)
	// Feed a 50ms 880Hz ping with send=0.8 at 120 BPM (1/2 beat = 0.25s = 11025 samples).
	pingFrames := DefaultSampleRate / 20
	for i := 0; i < pingFrames; i++ {
		s := float32(0.8 * math.Sin(2.0*math.Pi*880.0*float64(i)/DefaultSampleRate))
		echo.Process(s, s, 0.8, 120.0)
	}
	var tailEnergy float64
	for i := 0; i < DefaultSampleRate/2; i++ {
		eL, eR := echo.Process(0, 0, 0, 120.0)
		tailEnergy += float64(eL*eL + eR*eR)
	}
	if tailEnergy < 0.05 {
		t.Errorf("expected StereoDubEcho to ring out rhythmically after send stops, got tailEnergy=%.5f", tailEnergy)
	}

	// 4. End-to-end Party DJ transition between two analyzed tracks (one quiet -17 dBFS, one normal -11 dBFS):
	// verifies auto-gain loudness matching, 4/4 bar-downbeat synchronization, and punchy non-sagging RMS!
	analyzer := NewAnalyzer()
	bufA := SynthesizeElectronicTrack(SynthTrackSpec{
		ID: "party-a", Title: "Party A", BPM: 124, RootMIDI: 45, Minor: true,
		DurationSec: 44, IntroSec: 6, BuildSec: 4, OutroSec: 8, EnergyLevel: 0.92,
	}, DefaultSampleRate)
	bufB := SynthesizeElectronicTrack(SynthTrackSpec{
		ID: "party-b", Title: "Party B (Quiet Master)", BPM: 126, RootMIDI: 52, Minor: true,
		DurationSec: 44, IntroSec: 6, BuildSec: 4, OutroSec: 8, EnergyLevel: 0.52, // Quiet master!
	}, DefaultSampleRate)

	metaA := analyzer.Analyze(dj.PlaylistTrack{ID: "party-a", Title: "Party A"}, bufA)
	metaB := analyzer.Analyze(dj.PlaylistTrack{ID: "party-b", Title: "Party B"}, bufB)

	if gainB := ComputeAutoGain(&metaB); gainB <= ComputeAutoGain(&metaA)+0.10 {
		t.Errorf("expected quieter master Track B (Loudness=%.1fdB) to receive higher auto-gain (%.2f) than Track A (Loudness=%.1fdB, gain=%.2f)",
			metaB.LoudnessDB, gainB, metaA.LoudnessDB, ComputeAutoGain(&metaA))
	}

	plan := dj.BuildMixPlanWithStrategy(dj.DeckA, metaA, metaB, dj.StrategyParty)
	if plan.EffectiveStyle() == dj.StyleSmoothFade {
		t.Fatalf("expected non-fade party style for club tracks, got %q", plan.EffectiveStyle())
	}

	mixer := NewAudioMixer(DefaultSampleRate, NewClockedNullSink(DefaultSampleRate, DefaultChannels, true))
	mixer.LoadDeck(dj.DeckA, metaA, bufA, metaA.CueInForStrategy(dj.StrategyParty), true)
	mixer.LoadDeck(dj.DeckB, metaB, bufB, metaB.CueInForStrategy(dj.StrategyParty), false)
	mixer.ArmMixPlan(&plan)

	var preMixRMS, midMixRMS, postMixRMS []float64
	barSyncChecks := 0
	sawComplete := false

	maxBlocks := (40 * DefaultSampleRate) / mixerBlockFrames
	for i := 0; i < maxBlocks; i++ {
		mixer.RenderBlock(mixerBlockFrames)
		tel := mixer.Telemetry()
		switch {
		case tel.State == dj.StatePlaying && tel.ActiveDeck == dj.DeckA && tel.MasterRMS > 0.05:
			preMixRMS = append(preMixRMS, tel.MasterRMS)
		case tel.State == dj.StateMixing:
			if tel.MixProgress >= 0.30 && tel.MixProgress <= 0.70 {
				midMixRMS = append(midMixRMS, tel.MasterRMS)
				if plan.EffectiveStyle() == dj.StyleBassSwap && tel.DeckA.BeatInBar > 0 && tel.DeckB.BeatInBar > 0 {
					// Near middle of a beat (away from exact wrap edge), both decks must share the exact 1..4 BeatInBar!
					if tel.DeckA.BeatPhase > 0.15 && tel.DeckA.BeatPhase < 0.85 {
						barSyncChecks++
						if tel.DeckA.BeatInBar != tel.DeckB.BeatInBar {
							t.Fatalf("bar downbeat mismatch during 1:1 party mix: DeckA BeatInBar=%d (phase=%.2f) vs DeckB BeatInBar=%d (phase=%.2f)",
								tel.DeckA.BeatInBar, tel.DeckA.BeatPhase, tel.DeckB.BeatInBar, tel.DeckB.BeatPhase)
						}
					}
				}
			}
		case tel.State == dj.StatePlaying && tel.ActiveDeck == dj.DeckB && tel.MasterRMS > 0.05:
			postMixRMS = append(postMixRMS, tel.MasterRMS)
			if len(postMixRMS) >= 40 {
				sawComplete = true
			}
		}
		if sawComplete {
			break
		}
	}

	if !sawComplete || len(preMixRMS) == 0 || len(midMixRMS) == 0 || len(postMixRMS) == 0 {
		t.Fatalf("expected full Party DJ transition lifecycle (complete=%v pre=%d mid=%d post=%d)",
			sawComplete, len(preMixRMS), len(midMixRMS), len(postMixRMS))
	}

	mean := func(xs []float64) float64 {
		var s float64
		for _, v := range xs {
			s += v
		}
		return s / float64(len(xs))
	}
	preAvg := mean(preMixRMS)
	midAvg := mean(midMixRMS)
	postAvg := mean(postMixRMS)

	// Mid-transition energy must NOT collapse below 78% of outgoing/incoming energy (no fade-out dip!),
	// and auto-gain must bring quiet Track B within ±30% of Track A's RMS!
	if midAvg < math.Min(preAvg, postAvg)*0.78 {
		t.Errorf("mid-transition party energy sagged: pre=%.3f mid=%.3f post=%.3f", preAvg, midAvg, postAvg)
	}
	if postAvg < preAvg*0.72 {
		t.Errorf("expected auto-gain to lift quieter Track B close to Track A loudness: pre=%.3f post=%.3f", preAvg, postAvg)
	}
}

func TestPartyTransitionCurvesContinuityAndStyles(t *testing.T) {
	styles := []struct {
		style dj.TransitionStyle
		swap  float64
	}{
		{dj.StyleBassSwap, 0.50},
		{dj.StyleDropCut, 0.86},
		{dj.StyleVocalOverlay, 0.88},
		{dj.StyleFilterSweep, 0.50},
		{dj.StyleSmoothFade, 0.50},
	}

	for _, tc := range styles {
		t.Run(string(tc.style), func(t *testing.T) {
			c0 := ComputePartyTransitionCurves(tc.style, 0.0, 16.0, tc.swap, 0.35, 0.40)
			if c0.OutEQ.Low < 0.99 || c0.OutEQ.Mid < 0.99 || c0.OutEQ.High < 0.99 {
				t.Fatalf("%s p=0 expected outgoing unity EQ, got %+v", tc.style, c0.OutEQ)
			}
			if c0.InEQ.Low > 0.01 || c0.InEQ.Mid > 0.01 || c0.InEQ.High > 0.01 {
				t.Fatalf("%s p=0 expected incoming silent EQ, got %+v", tc.style, c0.InEQ)
			}

			c1 := ComputePartyTransitionCurves(tc.style, 1.0, 16.0, tc.swap, 0.35, 0.40)
			if c1.OutEQ.Low > 0.01 || c1.OutEQ.Mid > 0.01 || c1.OutEQ.High > 0.01 {
				t.Fatalf("%s p=1 expected outgoing silent EQ, got %+v", tc.style, c1.OutEQ)
			}
			if c1.InEQ.Low < 0.99 || c1.InEQ.Mid < 0.99 || c1.InEQ.High < 0.99 || math.Abs(c1.InFilter) > 0.01 {
				t.Fatalf("%s p=1 expected incoming full open unity EQ/filter, got EQ=%+v filt=%.3f", tc.style, c1.InEQ, c1.InFilter)
			}

			// Verify click-free C0 continuity across 2000 fine steps.
			prev := c0
			const steps = 2000
			for i := 1; i <= steps; i++ {
				p := float64(i) / float64(steps)
				cur := ComputePartyTransitionCurves(tc.style, p, 16.0, tc.swap, 0.35, 0.40)
				for _, d := range []float64{
					math.Abs(cur.OutEQ.Low - prev.OutEQ.Low),
					math.Abs(cur.OutEQ.Mid - prev.OutEQ.Mid),
					math.Abs(cur.OutEQ.High - prev.OutEQ.High),
					math.Abs(cur.InEQ.Low - prev.InEQ.Low),
					math.Abs(cur.InEQ.Mid - prev.InEQ.Mid),
					math.Abs(cur.InEQ.High - prev.InEQ.High),
					math.Abs(cur.OutFilter - prev.OutFilter),
					math.Abs(cur.InFilter - prev.InFilter),
				} {
					if d > 0.06 {
						t.Fatalf("%s discontinuity at p=%.4f (delta=%.4f): prev=%+v cur=%+v", tc.style, p, d, prev, cur)
					}
				}
				prev = cur
			}
		})
	}
}
