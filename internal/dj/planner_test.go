package dj

import (
	"math"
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
		"":              StrategyParty,
		"party":         StrategyParty,
		"PARTY-DJ":      StrategyParty,
		"auto":          StrategyParty,
		"smart":         StrategyParty,
		"conservative":  StrategyConservative,
		"classic":       StrategyConservative,
		"keep_the_beat": StrategyKeepTheBeat,
		"keep-the-beat": StrategyKeepTheBeat,
		"BEAT":          StrategyKeepTheBeat,
		"mashup":        StrategyMashup,
		"Mashup":        StrategyMashup,
		"unknown":       StrategyParty,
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

	// 3. Snappy Mashup with vocal lead-in overlays 4 bars (8s at 120 BPM) of vocals over outgoing beat
	// so incoming's beat kicks in immediately at outgoing's BeatCueOut via a sharp drop (~0.89 BeatSwapProgress).
	mash := BuildMixPlanWithStrategy(DeckA, out, in, StrategyMashup)
	if mash.Strategy != StrategyMashup {
		t.Errorf("expected StrategyMashup, got %q", mash.Strategy)
	}
	if mash.TransitionBars != 4 {
		t.Errorf("expected snappy 4-bar mashup on 12s vocal lead-in, got %d bars", mash.TransitionBars)
	}
	if mash.IncomingStart != 4*time.Second {
		t.Errorf("expected Mashup IncomingStart=4s (BeatCueIn 12s - 4 bars/8s), got %v", mash.IncomingStart)
	}
	if mash.TriggerTime+8*time.Second != out.BeatCueOut {
		t.Errorf("expected Mashup sharp drop TriggerTime(%v)+8s to land on BeatCueOut(%v)", mash.TriggerTime, out.BeatCueOut)
	}
	if mash.BeatSwapProgress < 0.84 || mash.BeatSwapProgress > 0.94 {
		t.Errorf("expected snappy Mashup BeatSwapProgress in [0.84, 0.94], got %.3f", mash.BeatSwapProgress)
	}

	// 4. Mashup when incoming has NO vocal intro (beat starts immediately at BeatCueIn):
	inNoLead := in
	inNoLead.MelodyCueIn = in.BeatCueIn
	mashNoLead := BuildMixPlanWithStrategy(DeckA, out, inNoLead, StrategyMashup)
	if mashNoLead.IncomingStart != inNoLead.BeatCueIn {
		t.Errorf("expected Mashup without melody lead-in to start at BeatCueIn=%v, got %v", inNoLead.BeatCueIn, mashNoLead.IncomingStart)
	}
	if mashNoLead.BeatSwapProgress < 0.84 || mashNoLead.BeatSwapProgress > 0.94 {
		t.Errorf("expected snappy Mashup BeatSwapProgress in [0.84, 0.94] without lead-in, got %.3f", mashNoLead.BeatSwapProgress)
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

func TestPreRampTargetAndLeadDuration(t *testing.T) {
	// 1. Exact BPM match -> unity target, zero lead duration.
	if r := PreRampTargetRatio(124, 124, 1, 1); math.Abs(r-1.0) > 1e-6 {
		t.Errorf("expected 1.0 for matching BPMs, got %.6f", r)
	}
	if d := PreRampLeadDuration(124, 124, 1, 1); d != 0 {
		t.Errorf("expected 0 lead duration for matching BPMs, got %v", d)
	}

	// 2. Modest 122 -> 128 BPM (+4.9%): full pre-ramp target within MaxPreRampLogShift.
	r := PreRampTargetRatio(122, 128, 1, 1)
	want := 128.0 / 122.0
	if math.Abs(r-want) > 1e-4 {
		t.Errorf("PreRampTargetRatio(122,128) = %.5f, want %.5f", r, want)
	}
	lead := PreRampLeadDuration(122, 128, 1, 1)
	if lead < 20*time.Second || lead > 40*time.Second {
		t.Errorf("PreRampLeadDuration(122,128) = %v, expected gentle 20..40s runway", lead)
	}

	// 3. Large 120 -> 132 BPM (+10%): capped to ±MaxPreRampLogShift so solo outgoing stays natural.
	rBig := PreRampTargetRatio(120, 132, 1, 1)
	maxAllowed := math.Exp(MaxPreRampLogShift)
	if math.Abs(rBig-maxAllowed) > 1e-4 {
		t.Errorf("expected large gap pre-ramp capped at %.5f, got %.5f", maxAllowed, rBig)
	}

	// 4. Harmonic 3:4 ratio (128 -> 96 BPM): exact harmonic alignment requires zero pre-ramp.
	if rHarm := PreRampTargetRatio(128, 96, 3, 4); math.Abs(rHarm-1.0) > 1e-6 {
		t.Errorf("expected 1.0 for exact 3:4 harmonic alignment, got %.6f", rHarm)
	}
	if dHarm := PreRampLeadDuration(128, 96, 3, 4); dHarm != 0 {
		t.Errorf("expected 0 lead duration for exact 3:4 harmonic alignment, got %v", dHarm)
	}
}

func makeConstantCurve(n int, v float64) []float64 {
	c := make([]float64, n)
	for i := range c {
		c[i] = v
	}
	return c
}

func setCurveWindow(curve []float64, dur, start, end time.Duration, v float64) {
	n := len(curve)
	if n == 0 || dur <= 0 {
		return
	}
	for i := 0; i < n; i++ {
		ts := time.Duration(float64(i) / float64(n-1) * float64(dur))
		if ts >= start && ts <= end {
			curve[i] = v
		}
	}
}

func TestMixPointOptimizerFindsLowMelodySnappyPocket(t *testing.T) {
	// Outgoing 180s track (120 BPM, Key 8A):
	//   12..130s: full beat + heavy vocals
	//   130..146s: clean instrumental drum pocket (Beat=0.90, Melody=0.08)
	//   146..162s: loud final vocal chorus (Beat=0.85, Melody=0.92) right before BeatCueOut (162s)
	//   162..180s: beatless outro
	dur := 180 * time.Second
	outEnergy := makeConstantCurve(180, 0.85)
	setCurveWindow(outEnergy, dur, 0, 12*time.Second, 0.30)
	setCurveWindow(outEnergy, dur, 162*time.Second, dur, 0.25)

	outBeat := makeConstantCurve(180, 0.88)
	setCurveWindow(outBeat, dur, 0, 12*time.Second, 0.05)
	setCurveWindow(outBeat, dur, 162*time.Second, dur, 0.05)

	outMel := makeConstantCurve(180, 0.88)
	setCurveWindow(outMel, dur, 130*time.Second, 146*time.Second, 0.08) // clean instrumental pocket!

	out := TrackMetadata{
		ID:            "out-vocal",
		BPM:           120.0,
		Key:           "8A",
		Duration:      dur,
		EnergyCurve:   outEnergy,
		BeatCurve:     outBeat,
		MelodyCurve:   outMel,
		OptimalCueIn:  12 * time.Second,
		OptimalCueOut: 162 * time.Second,
		BeatCueIn:     12 * time.Second,
		BeatCueOut:    162 * time.Second,
		HasBeat:       true,
	}

	// Incoming 180s track (124 BPM, clashing Key 2B): starts with vocals right at BeatCueIn=12s.
	inEnergy := makeConstantCurve(180, 0.85)
	setCurveWindow(inEnergy, dur, 0, 12*time.Second, 0.25)
	inBeat := makeConstantCurve(180, 0.90)
	setCurveWindow(inBeat, dur, 0, 12*time.Second, 0.05)
	inMel := makeConstantCurve(180, 0.82)

	in := TrackMetadata{
		ID:            "in-vocal",
		BPM:           124.0,
		Key:           "2B",
		Duration:      dur,
		EnergyCurve:   inEnergy,
		BeatCurve:     inBeat,
		MelodyCurve:   inMel,
		OptimalCueIn:  12 * time.Second,
		OptimalCueOut: 164 * time.Second,
		BeatCueIn:     12 * time.Second,
		BeatCueOut:    164 * time.Second,
		MelodyCueIn:   12 * time.Second,
		HasBeat:       true,
	}

	plan := BuildMixPlanWithStrategy(DeckA, out, in, StrategyKeepTheBeat)

	// Should choose a snappy transition (<= 4 bars) inside the clean 130..146s instrumental pocket,
	// avoiding the clashing 146..162s final vocal chorus!
	if plan.TransitionBars > 4 {
		t.Errorf("expected snappy transition (<= 4 bars) on clashing vocal tracks, got %d bars", plan.TransitionBars)
	}
	mixEnd := plan.TriggerTime + time.Duration(float64(plan.TransitionBars*4)*(60.0/out.BPM)*float64(time.Second))
	if plan.TriggerTime < 128*time.Second || mixEnd > 148*time.Second {
		t.Errorf("expected mix window [%v .. %v] to target clean instrumental pocket [130s..146s], not vocal chorus [146s..162s]",
			plan.TriggerTime, mixEnd)
	}
	if plan.IncomingStart < in.BeatCueIn {
		t.Errorf("KeepTheBeat must never cue incoming before BeatCueIn (%v), got %v", in.BeatCueIn, plan.IncomingStart)
	}
}

func TestMixPointOptimizerPrefersSnappyDropAtSectionBoundary(t *testing.T) {
	dur := 180 * time.Second
	outEnergy := makeConstantCurve(180, 0.88)
	setCurveWindow(outEnergy, dur, 0, 8*time.Second, 0.25)
	setCurveWindow(outEnergy, dur, 148*time.Second, dur, 0.30)

	outBeat := makeConstantCurve(180, 0.90)
	setCurveWindow(outBeat, dur, 0, 8*time.Second, 0.05)
	setCurveWindow(outBeat, dur, 148*time.Second, dur, 0.05)

	outMel := makeConstantCurve(180, 0.55)
	setCurveWindow(outMel, dur, 140*time.Second, 148*time.Second, 0.12)

	out := TrackMetadata{
		ID:          "out-drop",
		BPM:         120.0,
		Key:         "8A",
		Duration:    dur,
		EnergyCurve: outEnergy,
		BeatCurve:   outBeat,
		MelodyCurve: outMel,
		Segments: []AudioSegment{
			{Start: 0, Duration: 8 * time.Second, Type: "low_energy"},
			{Start: 8 * time.Second, Duration: 140 * time.Second, Type: "peak"},
			{Start: 148 * time.Second, Duration: 32 * time.Second, Type: "outro"},
		},
		OptimalCueIn:  8 * time.Second,
		OptimalCueOut: 148 * time.Second,
		BeatCueIn:     8 * time.Second,
		BeatCueOut:    148 * time.Second,
		HasBeat:       true,
	}

	inEnergy := makeConstantCurve(180, 0.90)
	setCurveWindow(inEnergy, dur, 0, 12*time.Second, 0.25)
	inBeat := makeConstantCurve(180, 0.92)
	setCurveWindow(inBeat, dur, 0, 12*time.Second, 0.05)
	inMel := makeConstantCurve(180, 0.20)

	in := TrackMetadata{
		ID:          "in-drop",
		BPM:         124.0,
		Key:         "3B",
		Duration:    dur,
		EnergyCurve: inEnergy,
		BeatCurve:   inBeat,
		MelodyCurve: inMel,
		Segments: []AudioSegment{
			{Start: 0, Duration: 12 * time.Second, Type: "low_energy"},
			{Start: 12 * time.Second, Duration: 148 * time.Second, Type: "peak"},
			{Start: 160 * time.Second, Duration: 20 * time.Second, Type: "outro"},
		},
		OptimalCueIn:  12 * time.Second,
		OptimalCueOut: 160 * time.Second,
		BeatCueIn:     12 * time.Second,
		BeatCueOut:    160 * time.Second,
		HasBeat:       true,
	}

	plan := BuildMixPlanWithStrategy(DeckA, out, in, StrategyConservative)
	if plan.TransitionBars != 2 && plan.TransitionBars != 4 {
		t.Errorf("expected snappy 2 or 4 bar drop at crisp peak->outro boundary, got %d bars", plan.TransitionBars)
	}
	mixEnd := plan.TriggerTime + time.Duration(float64(plan.TransitionBars*4)*(60.0/out.BPM)*float64(time.Second))
	if mixEnd < 145*time.Second || mixEnd > 150*time.Second {
		t.Errorf("expected transition end (%v) to land right on peak->outro boundary (~148s)", mixEnd)
	}
}

func TestMixPointOptimizerMashupPrefersCleanOutgoingDrumBed(t *testing.T) {
	dur := 180 * time.Second
	outEnergy := makeConstantCurve(180, 0.85)
	outBeat := makeConstantCurve(180, 0.90)
	setCurveWindow(outBeat, dur, 0, 12*time.Second, 0.05)
	setCurveWindow(outBeat, dur, 160*time.Second, dur, 0.05)

	// Outgoing has a clean 12s instrumental drum pocket (128..140s) followed by heavy vocals (140..160s).
	outMel := makeConstantCurve(180, 0.88)
	setCurveWindow(outMel, dur, 128*time.Second, 140*time.Second, 0.06)

	out := TrackMetadata{
		ID:            "out-mash",
		BPM:           120.0,
		Key:           "8A",
		Duration:      dur,
		EnergyCurve:   outEnergy,
		BeatCurve:     outBeat,
		MelodyCurve:   outMel,
		OptimalCueIn:  12 * time.Second,
		OptimalCueOut: 160 * time.Second,
		BeatCueIn:     12 * time.Second,
		BeatCueOut:    160 * time.Second,
		HasBeat:       true,
	}

	// Incoming has an 8s (4-bar) beatless vocal intro (4..12s) leading directly into BeatCueIn (12s).
	inEnergy := makeConstantCurve(180, 0.85)
	inBeat := makeConstantCurve(180, 0.92)
	setCurveWindow(inBeat, dur, 0, 12*time.Second, 0.02)
	inMel := makeConstantCurve(180, 0.85)
	setCurveWindow(inMel, dur, 0, 4*time.Second, 0.05)

	in := TrackMetadata{
		ID:            "in-mash",
		BPM:           120.0,
		Key:           "8A",
		Duration:      dur,
		EnergyCurve:   inEnergy,
		BeatCurve:     inBeat,
		MelodyCurve:   inMel,
		OptimalCueIn:  4 * time.Second,
		OptimalCueOut: 160 * time.Second,
		BeatCueIn:     12 * time.Second,
		BeatCueOut:    160 * time.Second,
		MelodyCueIn:   4 * time.Second,
		HasBeat:       true,
	}

	plan := BuildMixPlanWithStrategy(DeckA, out, in, StrategyMashup)
	if plan.IncomingStart >= in.BeatCueIn {
		t.Errorf("expected Mashup to cue vocal lead-in before BeatCueIn (12s), got %v", plan.IncomingStart)
	}
	mixEnd := plan.TriggerTime + time.Duration(float64(plan.TransitionBars*4)*(60.0/out.BPM)*float64(time.Second))
	if plan.TriggerTime < 126*time.Second || mixEnd > 142*time.Second {
		t.Errorf("expected Mashup to overlay incoming vocals on outgoing clean drum bed [128..140s], got [%v .. %v]",
			plan.TriggerTime, mixEnd)
	}
}

func TestMixPointOptimizerKeepTheBeatAvoidsBeatlessBreakdown(t *testing.T) {
	dur := 180 * time.Second
	outEnergy := makeConstantCurve(180, 0.85)
	outBeat := makeConstantCurve(180, 0.90)
	setCurveWindow(outBeat, dur, 0, 12*time.Second, 0.05)
	// Beatless breakdown from 128..144s (even though melody is quiet there, KeepTheBeat MUST NOT mix in it!).
	setCurveWindow(outBeat, dur, 128*time.Second, 144*time.Second, 0.02)
	setCurveWindow(outBeat, dur, 162*time.Second, dur, 0.02)

	outMel := makeConstantCurve(180, 0.65)
	setCurveWindow(outMel, dur, 128*time.Second, 144*time.Second, 0.05)

	out := TrackMetadata{
		ID:            "out-break",
		BPM:           120.0,
		Key:           "8A",
		Duration:      dur,
		EnergyCurve:   outEnergy,
		BeatCurve:     outBeat,
		MelodyCurve:   outMel,
		OptimalCueIn:  12 * time.Second,
		OptimalCueOut: 162 * time.Second,
		BeatCueIn:     12 * time.Second,
		BeatCueOut:    162 * time.Second,
		HasBeat:       true,
	}

	inBeat := makeConstantCurve(180, 0.90)
	setCurveWindow(inBeat, dur, 0, 12*time.Second, 0.02)
	in := TrackMetadata{
		ID:            "in-solid",
		BPM:           120.0,
		Key:           "8A",
		Duration:      dur,
		EnergyCurve:   makeConstantCurve(180, 0.85),
		BeatCurve:     inBeat,
		MelodyCurve:   makeConstantCurve(180, 0.30),
		OptimalCueIn:  12 * time.Second,
		OptimalCueOut: 162 * time.Second,
		BeatCueIn:     12 * time.Second,
		BeatCueOut:    162 * time.Second,
		HasBeat:       true,
	}

	plan := BuildMixPlanWithStrategy(DeckA, out, in, StrategyKeepTheBeat)
	mixEnd := plan.TriggerTime + time.Duration(float64(plan.TransitionBars*4)*(60.0/out.BPM)*float64(time.Second))
	avgBeat, minBeat, _ := curveRangeStats(out.BeatCurve, out.Duration, plan.TriggerTime, mixEnd)
	if avgBeat < 0.50 || minBeat < 0.25 {
		t.Errorf("KeepTheBeat chose window [%v .. %v] inside beatless breakdown (avgBeat=%.2f minBeat=%.2f)",
			plan.TriggerTime, mixEnd, avgBeat, minBeat)
	}
	if plan.IncomingStart < in.BeatCueIn {
		t.Errorf("KeepTheBeat cued incoming before BeatCueIn: got %v, want >= %v", plan.IncomingStart, in.BeatCueIn)
	}
}

func makeBarBeatGrid(bpm float64, firstBarOffset, dur time.Duration) ([]time.Duration, int) {
	beatDur := time.Duration((60.0 / bpm) * float64(time.Second))
	var prefix []time.Duration
	for ts := firstBarOffset - beatDur; ts >= 0; ts -= beatDur {
		prefix = append(prefix, ts)
	}
	downIdx := len(prefix)
	var grid []time.Duration
	for i := len(prefix) - 1; i >= 0; i-- {
		grid = append(grid, prefix[i])
	}
	for ts := firstBarOffset; ts < dur; ts += beatDur {
		grid = append(grid, ts)
	}
	return grid, downIdx
}

func TestPartyPlannerSelectsStylesByElementsAndAvoidsFadeInOut(t *testing.T) {
	dur := 180 * time.Second
	// Non-zero off-beat bar anchor (0.75s = Beat 1 of Bar 1, whereas 0.25s is Beat 4 pickup!)
	// to verify TriggerTime and IncomingStart snap strictly to 4/4 Bar Downbeats (beatInBar == 0).
	outGrid, outDownIdx := makeBarBeatGrid(120.0, 750*time.Millisecond, dur)
	inGrid, inDownIdx := makeBarBeatGrid(122.0, 600*time.Millisecond, dur)

	// 1. Rhythmic Club Groove Pair -> StyleBassSwap, 100% bar-downbeat aligned, NEVER StyleSmoothFade.
	t.Run("GrooveBassSwapOnBarDownbeats", func(t *testing.T) {
		outBeat := makeConstantCurve(180, 0.90)
		setCurveWindow(outBeat, dur, 0, 8*time.Second, 0.05)
		setCurveWindow(outBeat, dur, 160*time.Second, dur, 0.05)
		outVoc := makeConstantCurve(180, 0.65)
		setCurveWindow(outVoc, dur, 136*time.Second, 160*time.Second, 0.08) // Clean 12-bar instrumental outro groove

		out := TrackMetadata{
			ID: "club-out", BPM: 120.0, Key: "8A", Duration: dur,
			EnergyCurve: makeConstantCurve(180, 0.85), BeatCurve: outBeat, RhythmCurve: outBeat, VocalCurve: outVoc,
			BeatGrid: outGrid, DownbeatIndex: outDownIdx, BarOffset: outGrid[outDownIdx],
			OptimalCueIn: 8750 * time.Millisecond, OptimalCueOut: 158750 * time.Millisecond,
			BeatCueIn: 8750 * time.Millisecond, BeatCueOut: 158750 * time.Millisecond, HasBeat: true, Analyzed: true,
		}

		inBeat := makeConstantCurve(180, 0.90)
		setCurveWindow(inBeat, dur, 0, 12*time.Second, 0.05)
		inRhy := makeConstantCurve(180, 0.90)
		setCurveWindow(inRhy, dur, 0, 4*time.Second, 0.05) // 4..12s percussive hi-hat groove intro before kick!
		inVoc := makeConstantCurve(180, 0.10)
		setCurveWindow(inVoc, dur, 36*time.Second, 140*time.Second, 0.80)

		in := TrackMetadata{
			ID: "club-in", BPM: 122.0, Key: "9A", Duration: dur,
			EnergyCurve: makeConstantCurve(180, 0.86), BeatCurve: inBeat, RhythmCurve: inRhy, VocalCurve: inVoc,
			BeatGrid: inGrid, DownbeatIndex: inDownIdx, BarOffset: inGrid[inDownIdx],
			OptimalCueIn: 12 * time.Second, OptimalCueOut: 160 * time.Second,
			RhythmCueIn: 4534 * time.Millisecond, BeatCueIn: 12403 * time.Millisecond, BeatCueOut: 160 * time.Second,
			MelodyCueIn: 12403 * time.Millisecond, HasBeat: true, Analyzed: true,
		}

		plan := BuildMixPlanWithStrategy(DeckA, out, in, StrategyParty)
		if plan.EffectiveStyle() != StyleBassSwap {
			t.Errorf("expected StyleBassSwap on clean rhythmic club tracks, got %q", plan.EffectiveStyle())
		}
		if plan.EffectiveStyle() == StyleSmoothFade {
			t.Fatalf("Party planner must NOT fall back to fade-in-out on beat-driven tracks")
		}
		_, _, outTrigBib, _ := out.BeatAndBarPhaseAt(plan.TriggerTime)
		if outTrigBib != 0 {
			t.Errorf("expected TriggerTime (%v) on exact 4/4 Bar Downbeat (beatInBar=0), got beatInBar=%d", plan.TriggerTime, outTrigBib)
		}
		_, _, inStartBib, _ := in.BeatAndBarPhaseAt(plan.IncomingStart)
		if inStartBib != 0 {
			t.Errorf("expected IncomingStart (%v) on exact 4/4 Bar Downbeat (beatInBar=0), got beatInBar=%d", plan.IncomingStart, inStartBib)
		}
	})

	// 2. Incoming Vocal Intro + Outgoing Clean Drum Bed -> Party DJ automatically picks StyleVocalOverlay!
	t.Run("AutoVocalOverlayWhenIncomingHasVocalIntroAndOutgoingHasCleanDrumBed", func(t *testing.T) {
		outBeat := makeConstantCurve(180, 0.92)
		setCurveWindow(outBeat, dur, 160*time.Second, dur, 0.04)
		outVoc := makeConstantCurve(180, 0.72)
		setCurveWindow(outVoc, dur, 144*time.Second, 160*time.Second, 0.05) // 8-bar clean drum bed before BeatCueOut

		out := TrackMetadata{
			ID: "drum-bed", BPM: 120.0, Key: "8A", Duration: dur,
			EnergyCurve: makeConstantCurve(180, 0.85), BeatCurve: outBeat, VocalCurve: outVoc,
			BeatGrid: outGrid, DownbeatIndex: outDownIdx, BarOffset: outGrid[outDownIdx],
			OptimalCueIn: 8750 * time.Millisecond, OptimalCueOut: 158750 * time.Millisecond,
			BeatCueIn: 8750 * time.Millisecond, BeatCueOut: 158750 * time.Millisecond, HasBeat: true, Analyzed: true,
		}

		inBeat := makeConstantCurve(180, 0.92)
		setCurveWindow(inBeat, dur, 0, 12*time.Second, 0.04) // Beatless 0..12s
		inVoc := makeConstantCurve(180, 0.85)
		setCurveWindow(inVoc, dur, 0, 4*time.Second, 0.02) // 4..12s (4 bars) vocal acapella hook leading into 12s drop!

		SameGrid, SameDown := makeBarBeatGrid(120.0, 0, dur)
		in := TrackMetadata{
			ID: "vocal-hook", BPM: 120.0, Key: "8A", Duration: dur,
			EnergyCurve: makeConstantCurve(180, 0.85), BeatCurve: inBeat, VocalCurve: inVoc,
			BeatGrid: SameGrid, DownbeatIndex: SameDown, BarOffset: 0,
			OptimalCueIn: 4 * time.Second, OptimalCueOut: 160 * time.Second,
			BeatCueIn: 12 * time.Second, BeatCueOut: 160 * time.Second, MelodyCueIn: 4 * time.Second,
			HasBeat: true, Analyzed: true,
		}

		plan := BuildMixPlanWithStrategy(DeckA, out, in, StrategyParty)
		if plan.EffectiveStyle() != StyleVocalOverlay {
			t.Errorf("expected StrategyParty to auto-select StyleVocalOverlay for clean vocal tease, got %q (plan=%+v)", plan.EffectiveStyle(), plan)
		}
		if plan.IncomingStart >= in.BeatCueIn {
			t.Errorf("expected VocalOverlay IncomingStart (%v) < BeatCueIn (%v)", plan.IncomingStart, in.BeatCueIn)
		}
	})

	// 3. Persistent Outgoing Vocals or Key Clash -> Party DJ selects StyleFilterSweep (HPF + Dub Echo) instead of clashing mids!
	t.Run("FilterSweepWhenOutgoingVocalsPersistAndKeysClash", func(t *testing.T) {
		outBeat := makeConstantCurve(180, 0.88)
		outVoc := makeConstantCurve(180, 0.82) // Singer sings all the way to the end!
		out := TrackMetadata{
			ID: "nonstop-vox", BPM: 120.0, Key: "8A", Duration: dur,
			EnergyCurve: makeConstantCurve(180, 0.85), BeatCurve: outBeat, VocalCurve: outVoc,
			OptimalCueIn: 8 * time.Second, OptimalCueOut: 156 * time.Second,
			BeatCueIn: 8 * time.Second, BeatCueOut: 156 * time.Second, HasBeat: true, Analyzed: true,
		}
		inBeat := makeConstantCurve(180, 0.90)
		setCurveWindow(inBeat, dur, 0, 12*time.Second, 0.04)
		in := TrackMetadata{
			ID: "clash-key", BPM: 128.0, Key: "2B", Duration: dur, // Key clash (dist=7) + +6.7% BPM jump!
			EnergyCurve: makeConstantCurve(180, 0.85), BeatCurve: inBeat, VocalCurve: makeConstantCurve(180, 0.65),
			OptimalCueIn: 12 * time.Second, OptimalCueOut: 156 * time.Second,
			BeatCueIn: 12 * time.Second, BeatCueOut: 156 * time.Second, MelodyCueIn: 12 * time.Second,
			HasBeat: true, Analyzed: true,
		}

		plan := BuildMixPlanWithStrategy(DeckA, out, in, StrategyParty)
		if plan.EffectiveStyle() != StyleFilterSweep && plan.EffectiveStyle() != StyleDropCut {
			t.Errorf("expected StyleFilterSweep or StyleDropCut on clashing persistent-vocal pair, got %q", plan.EffectiveStyle())
		}
	})

	// 4. SmoothFade ONLY when both tracks are beatless/ambient and harmonically compatible!
	t.Run("SmoothFadeReservedStrictlyForBeatlessHarmonicBridges", func(t *testing.T) {
		ambOut := TrackMetadata{
			ID: "amb-out", BPM: 118.0, Key: "8A", Duration: 120 * time.Second,
			EnergyCurve: makeConstantCurve(120, 0.45),
			BeatCurve:   makeConstantCurve(120, 0.02),
			RhythmCurve: makeConstantCurve(120, 0.05),
			VocalCurve:  makeConstantCurve(120, 0.20),
			OptimalCueIn: 8 * time.Second, OptimalCueOut: 104 * time.Second,
			HasBeat: false, Analyzed: true,
		}
		ambIn := TrackMetadata{
			ID: "amb-in", BPM: 118.0, Key: "9A", Duration: 120 * time.Second,
			EnergyCurve: makeConstantCurve(120, 0.48),
			BeatCurve:   makeConstantCurve(120, 0.02),
			RhythmCurve: makeConstantCurve(120, 0.04),
			VocalCurve:  makeConstantCurve(120, 0.22),
			OptimalCueIn: 8 * time.Second, OptimalCueOut: 104 * time.Second,
			HasBeat: false, Analyzed: true,
		}

		plan := BuildMixPlanWithStrategy(DeckA, ambOut, ambIn, StrategyParty)
		if plan.EffectiveStyle() != StyleSmoothFade {
			t.Errorf("expected StyleSmoothFade when both tracks are beatless & harmonically compatible, got %q", plan.EffectiveStyle())
		}
	})
}
