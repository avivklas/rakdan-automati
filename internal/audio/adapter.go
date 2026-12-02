package audio

import (
	"context"
	"time"

	"rakdan-automati/internal/dj"
)

// MixerAdapter adapts *AudioMixer to satisfy dj.MixerEngine cleanly without circular imports.
type MixerAdapter struct {
	mixer  *AudioMixer
	events chan dj.EngineEvent
}

// NewMixerAdapter wraps an AudioMixer and forwards its lifecycle events as dj.EngineEvent.
func NewMixerAdapter(ctx context.Context, m *AudioMixer) *MixerAdapter {
	a := &MixerAdapter{
		mixer:  m,
		events: make(chan dj.EngineEvent, 16),
	}
	go func() {
		src := m.Events()
		for {
			select {
			case <-ctx.Done():
				return
			case ev := <-src:
				mapped := dj.EngineEvent{
					Type:            dj.EngineEventType(ev.Type),
					ActiveDeck:      ev.ActiveDeck,
					FinishedTrackID: ev.FinishedTrackID,
					IncomingTrackID: ev.IncomingTrackID,
				}
				select {
				case a.events <- mapped:
				case <-ctx.Done():
					return
				}
			}
		}
	}()
	return a
}

func (a *MixerAdapter) LoadDeck(id dj.DeckID, meta dj.TrackMetadata, pcm dj.PCMData, cueStart time.Duration, autoPlay bool) {
	buf, _ := pcm.(*Buffer)
	a.mixer.LoadDeck(id, meta, buf, cueStart, autoPlay)
}

func (a *MixerAdapter) SetDeckAnalyzing(id dj.DeckID, analyzing bool) {
	a.mixer.SetDeckAnalyzing(id, analyzing)
}

func (a *MixerAdapter) ArmMixPlan(plan *dj.MixPlan) {
	a.mixer.ArmMixPlan(plan)
}

func (a *MixerAdapter) Play()                    { a.mixer.Play() }
func (a *MixerAdapter) Pause()                   { a.mixer.Pause() }
func (a *MixerAdapter) Stop()                    { a.mixer.Stop() }
func (a *MixerAdapter) SetMasterVolume(v float64) { a.mixer.SetMasterVolume(v) }
func (a *MixerAdapter) SetMuted(m bool)          { a.mixer.SetMuted(m) }

func (a *MixerAdapter) TriggerMixNow() bool { return a.mixer.TriggerMixNow() }

func (a *MixerAdapter) ForceSwapToStandby() (dj.DeckID, string, string, bool) {
	return a.mixer.ForceSwapToStandby()
}

func (a *MixerAdapter) Telemetry() dj.EngineTelemetry {
	t := a.mixer.Telemetry()
	return dj.EngineTelemetry{
		State:        t.State,
		ActiveDeck:   t.ActiveDeck,
		Crossfader:   t.Crossfader,
		MixProgress:  t.MixProgress,
		DeckA:        t.DeckA,
		DeckB:        t.DeckB,
		ArmedPlan:    t.ArmedPlan,
		MasterRMS:    t.MasterRMS,
		MasterVolume: t.MasterVolume,
		Muted:        t.Muted,
	}
}

func (a *MixerAdapter) EngineEvents() <-chan dj.EngineEvent {
	return a.events
}

// AnalysisAdapter adapts *AnalysisWorker to satisfy dj.AnalysisScheduler.
type AnalysisAdapter struct {
	worker *AnalysisWorker
}

// NewAnalysisAdapter wraps an AnalysisWorker for use by DJController.
func NewAnalysisAdapter(w *AnalysisWorker) *AnalysisAdapter {
	return &AnalysisAdapter{worker: w}
}

func (a *AnalysisAdapter) Enqueue(track dj.PlaylistTrack, resultCh chan dj.AnalyzedTrack) {
	internalRes := make(chan AnalysisResult, 1)
	go func() {
		r := <-internalRes
		resultCh <- dj.AnalyzedTrack{
			TrackID: r.TrackID,
			Meta:    r.Meta,
			PCM:     r.Buffer,
			Err:     r.Err,
		}
	}()
	a.worker.Jobs() <- TrackJob{
		Track:  track,
		Result: internalRes,
	}
}
