package dj

import (
	"math/rand"
	"testing"
	"time"
)

func TestBuildMixPlan(t *testing.T) {
	out := TrackMetadata{
		ID:            "t1",
		BPM:           124.0,
		Duration:      60 * time.Second,
		OptimalCueIn:  10 * time.Second,
		OptimalCueOut: 50 * time.Second,
	}
	in := TrackMetadata{
		ID:            "t2",
		BPM:           128.0,
		Duration:      60 * time.Second,
		OptimalCueIn:  12 * time.Second,
		OptimalCueOut: 48 * time.Second,
	}

	plan := BuildMixPlan(DeckA, out, in)
	if plan.OutgoingTrackID != "t1" || plan.IncomingTrackID != "t2" {
		t.Fatalf("unexpected track IDs in plan: %+v", plan)
	}
	if plan.IncomingStart != 12*time.Second {
		t.Errorf("expected IncomingStart=%v, got %v", in.OptimalCueIn, plan.IncomingStart)
	}
	if plan.TargetBPM != 124.0 {
		t.Errorf("expected TargetBPM=124.0, got %.1f", plan.TargetBPM)
	}
	if plan.TriggerTime >= out.OptimalCueOut || plan.TriggerTime <= out.OptimalCueIn {
		t.Errorf("TriggerTime=%v should sit between CueIn (%v) and CueOut (%v)", plan.TriggerTime, out.OptimalCueIn, out.OptimalCueOut)
	}
}

func TestCamelotDistance(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"8A", "8A", 0},
		{"8A", "9A", 1},
		{"8A", "7A", 1},
		{"8A", "8B", 1},
		{"12A", "1A", 1},
		{"8A", "2A", 6},
	}
	for _, tc := range cases {
		if got := CamelotDistance(tc.a, tc.b); got != tc.want {
			t.Errorf("CamelotDistance(%q, %q) = %d, want %d", tc.a, tc.b, got, tc.want)
		}
	}
}

func TestSelectNextTrackModes(t *testing.T) {
	queue := []PlaylistTrack{
		{ID: "1", BPM: 122, Key: "8A", Energy: 0.70, Played: true},
		{ID: "2", BPM: 138, Key: "2B", Energy: 0.98, Played: false},
		{ID: "3", BPM: 124, Key: "9A", Energy: 0.76, Played: false},
	}
	curMeta := &TrackMetadata{ID: "1", BPM: 122, Key: "8A", AvgEnergy: 0.70}

	if idx := SelectNextTrackIndex(queue, 0, ModeSequential, curMeta, nil); idx != 1 {
		t.Errorf("ModeSequential expected idx=1, got %d", idx)
	}
	if idx := SelectNextTrackIndex(queue, 0, ModeEnergySort, curMeta, nil); idx != 2 {
		t.Errorf("ModeEnergySort expected harmonically/tempo-closest idx=2, got %d", idx)
	}
	idx := SelectNextTrackIndex(queue, 0, ModeRandom, curMeta, rand.New(rand.NewSource(42)))
	if idx != 1 && idx != 2 {
		t.Errorf("ModeRandom returned invalid unplayed idx=%d", idx)
	}
}

func TestParseCueStrategy(t *testing.T) {
	cases := map[string]CueStrategy{
		"":              StrategyConservative,
		"conservative":  StrategyConservative,
		"keep_the_beat": StrategyKeepTheBeat,
		"keep-the-beat": StrategyKeepTheBeat,
		"BEAT":          StrategyKeepTheBeat,
		"mashup":        StrategyMashup,
		"Mashup":        StrategyMashup,
		"unknown":       StrategyConservative,
	}
	for in, want := range cases {
		if got := ParseCueStrategy(in); got != want {
			t.Errorf("ParseCueStrategy(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestBuildMixPlanWithStrategies(t *testing.T) {
	// Outgoing track has a loud beatless vocal intro (0..12s) and loud beatless vocal outro (150..180s).
	out := TrackMetadata{
		ID:            "out-1",
		BPM:           120.0,
		Duration:      180 * time.Second,
		OptimalCueIn:  2 * time.Second,
		OptimalCueOut: 170 * time.Second,
		BeatCueIn:     12 * time.Second,
		BeatCueOut:    150 * time.Second,
		MelodyCueIn:   0,
		HasBeat:       true,
	}
	// Incoming track has a 12s vocal/melody intro (0..12s) before the beat kicks in at 12s.
	in := TrackMetadata{
		ID:            "in-1",
		BPM:           120.0,
		Duration:      180 * time.Second,
		OptimalCueIn:  2 * time.Second,
		OptimalCueOut: 168 * time.Second,
		BeatCueIn:     12 * time.Second,
		BeatCueOut:    152 * time.Second,
		MelodyCueIn:   0,
		HasBeat:       true,
	}

	// 1. Conservative matches BuildMixPlan identically.
	cons := BuildMixPlanWithStrategy(DeckA, out, in, StrategyConservative)
	legacy := BuildMixPlan(DeckA, out, in)
	if cons != legacy {
		t.Fatalf("Conservative plan differs from BuildMixPlan: cons=%+v legacy=%+v", cons, legacy)
	}
	if cons.IncomingStart != out.OptimalCueIn || cons.TransitionBars != 8 {
		t.Errorf("unexpected conservative plan: %+v", cons)
	}

	// 2. Keep-the-Beat MUST cue incoming at BeatCueIn (12s) and finish before BeatCueOut (150s).
	ktb := BuildMixPlanWithStrategy(DeckA, out, in, StrategyKeepTheBeat)
	if ktb.Strategy != StrategyKeepTheBeat {
		t.Errorf("expected StrategyKeepTheBeat, got %q", ktb.Strategy)
	}
	if ktb.IncomingStart != in.BeatCueIn {
		t.Errorf("KeepTheBeat IncomingStart=%v, want BeatCueIn=%v", ktb.IncomingStart, in.BeatCueIn)
	}
	if ktb.TriggerTime >= out.BeatCueOut || ktb.TriggerTime < out.BeatCueOut-20*time.Second {
		t.Errorf("KeepTheBeat TriggerTime=%v should complete around BeatCueOut=%v", ktb.TriggerTime, out.BeatCueOut)
	}

	// 3. Mashup with vocal lead-in cues incoming BEFORE BeatCueIn so vocals mash over outgoing beat
	// and incoming beat drops right at BeatSwapProgress!
	mash := BuildMixPlanWithStrategy(DeckA, out, in, StrategyMashup)
	if mash.Strategy != StrategyMashup {
		t.Errorf("expected StrategyMashup, got %q", mash.Strategy)
	}
	if mash.TransitionBars != 12 {
		t.Errorf("expected 12-bar mashup on full-length tracks, got %d bars", mash.TransitionBars)
	}
	if mash.IncomingStart >= in.BeatCueIn {
		t.Errorf("expected Mashup IncomingStart (%v) < BeatCueIn (%v) to layer vocal intro over outgoing beat", mash.IncomingStart, in.BeatCueIn)
	}
	if mash.BeatSwapProgress < 0.40 || mash.BeatSwapProgress > 0.80 {
		t.Errorf("expected Mashup BeatSwapProgress in [0.40, 0.80], got %.3f", mash.BeatSwapProgress)
	}
	// At 120 BPM, 12 bars = 48 beats = 24s; 12s vocal lead-in = 24 beats -> BeatSwapProgress = 24/48 = 0.50!
	if mash.IncomingStart != 0 || mash.BeatSwapProgress != 0.50 {
		t.Errorf("expected exact bar-aligned mashup start=0s & BeatSwapProgress=0.50, got start=%v swap=%.3f", mash.IncomingStart, mash.BeatSwapProgress)
	}

	// 4. Mashup when incoming has NO vocal intro (beat starts immediately at BeatCueIn):
	inNoLead := in
	inNoLead.MelodyCueIn = in.BeatCueIn
	mashNoLead := BuildMixPlanWithStrategy(DeckA, out, inNoLead, StrategyMashup)
	if mashNoLead.IncomingStart != inNoLead.BeatCueIn {
		t.Errorf("expected Mashup without melody lead-in to start at BeatCueIn=%v, got %v", inNoLead.BeatCueIn, mashNoLead.IncomingStart)
	}
	if mashNoLead.BeatSwapProgress != 0.65 {
		t.Errorf("expected default Mashup BeatSwapProgress=0.65 without lead-in, got %.3f", mashNoLead.BeatSwapProgress)
	}
}

func TestSelectHarmonicBeatRatio(t *testing.T) {
	cases := []struct {
		outBPM  float64
		inBPM   float64
		wantIn  int
		wantOut int
	}{
		{124, 128, 1, 1}, // close BPM -> 1:1
		{120, 130, 1, 1}, // within ±11% -> 1:1
		{128, 96, 3, 4},  // 0.75 -> 3:4
		{96, 128, 4, 3},  // 1.333 -> 4:3
		{135, 90, 2, 3},  // 0.667 -> 2:3
		{90, 135, 3, 2},  // 1.500 -> 3:2
		{150, 76, 1, 2},  // ~0.50 -> 1:2 half-time
		{75, 148, 2, 1},  // ~2.00 -> 2:1 double-time
	}
	for _, tc := range cases {
		gotIn, gotOut := SelectHarmonicBeatRatio(tc.outBPM, tc.inBPM)
		if gotIn != tc.wantIn || gotOut != tc.wantOut {
			t.Errorf("SelectHarmonicBeatRatio(%.0f, %.0f) = %d:%d, want %d:%d",
				tc.outBPM, tc.inBPM, gotIn, gotOut, tc.wantIn, tc.wantOut)
		}
	}

	// Verify BuildMixPlanWithStrategy aligns bars and populates BeatRatioIn/Out for 96 -> 128 (4:3).
	out := TrackMetadata{ID: "a", BPM: 96, Duration: 180 * time.Second, OptimalCueIn: 8 * time.Second, OptimalCueOut: 160 * time.Second, BeatCueIn: 8 * time.Second, BeatCueOut: 160 * time.Second, HasBeat: true}
	in := TrackMetadata{ID: "b", BPM: 128, Duration: 180 * time.Second, OptimalCueIn: 8 * time.Second, OptimalCueOut: 160 * time.Second, BeatCueIn: 16 * time.Second, BeatCueOut: 160 * time.Second, MelodyCueIn: 4 * time.Second, HasBeat: true}

	plan := BuildMixPlanWithStrategy(DeckA, out, in, StrategyKeepTheBeat)
	if plan.BeatRatioIn != 4 || plan.BeatRatioOut != 3 {
		t.Fatalf("expected 4:3 harmonic ratio, got %d:%d", plan.BeatRatioIn, plan.BeatRatioOut)
	}
	if plan.TransitionBars%3 != 0 {
		t.Errorf("expected TransitionBars to be a multiple of 3 for 4:3 harmonic bar alignment, got %d", plan.TransitionBars)
	}

	mashPlan := BuildMixPlanWithStrategy(DeckA, out, in, StrategyMashup)
	if mashPlan.BeatRatioIn != 4 || mashPlan.BeatRatioOut != 3 {
		t.Fatalf("expected 4:3 harmonic ratio in mashup plan, got %d:%d", mashPlan.BeatRatioIn, mashPlan.BeatRatioOut)
	}
	if mashPlan.IncomingStart >= in.BeatCueIn {
		t.Errorf("expected harmonic mashup IncomingStart (%v) < BeatCueIn (%v)", mashPlan.IncomingStart, in.BeatCueIn)
	}
}
