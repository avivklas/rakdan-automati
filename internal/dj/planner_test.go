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
