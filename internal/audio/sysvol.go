package audio

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"rakdan-automati/internal/dj"
)

// SystemVolumeController reads and mutates the Raspberry Pi / host OS hardware audio volume.
type SystemVolumeController interface {
	Status() dj.SystemVolumeStatus
	Refresh(ctx context.Context) dj.SystemVolumeStatus
	SetVolume(ctx context.Context, percent int) (dj.SystemVolumeStatus, error)
	SetMuted(ctx context.Context, muted bool) (dj.SystemVolumeStatus, error)
}

type cmdRunner func(ctx context.Context, name string, args ...string) (string, error)
type lookPathFunc func(file string) (string, error)
type readFileFunc func(name string) ([]byte, error)

// LinuxSystemVolume controls the Raspberry Pi / Linux machine audio mixer using
// ALSA (amixer -M), PipeWire (wpctl), or PulseAudio (pactl) without CGo.
type LinuxSystemVolume struct {
	prefCard    string
	prefControl string

	runCmd   cmdRunner
	lookPath lookPathFunc
	readFile readFileFunc

	mu          sync.Mutex
	backend     string // "amixer", "wpctl", "pactl", or ""
	alsaCard    string // "" for default, or card number/name (e.g. "0", "2")
	alsaControl string // e.g. "Headphone", "PCM", "Master", "Speaker"
	hasSwitch   bool   // true if ALSA control supports [on]/[off] mute toggle
	lastNonZero int    // saved volume when emulating mute on switchless controls (e.g. Pi PCM)
	cached      dj.SystemVolumeStatus
	discovered  bool
}

// NewLinuxSystemVolume creates a host OS mixer controller. Optional alsaCard and alsaControl
// override auto-detection (e.g. card "2", control "Headphone" or "PCM").
func NewLinuxSystemVolume(alsaCard, alsaControl string) *LinuxSystemVolume {
	sv := &LinuxSystemVolume{
		prefCard:    strings.TrimSpace(alsaCard),
		prefControl: strings.TrimSpace(alsaControl),
		lastNonZero: 85,
		runCmd: func(ctx context.Context, name string, args ...string) (string, error) {
			cmd := exec.CommandContext(ctx, name, args...)
			out, err := cmd.CombinedOutput()
			return string(out), err
		},
		lookPath: exec.LookPath,
		readFile: os.ReadFile,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	sv.Refresh(ctx)
	return sv
}

// RunRefreshLoop periodically refreshes the cached system volume so external changes
// (e.g. alsamixer or desktop volume slider) are reflected in WebSocket telemetry.
func (s *LinuxSystemVolume) RunRefreshLoop(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 3 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			rctx, cancel := context.WithTimeout(ctx, 2*time.Second)
			s.Refresh(rctx)
			cancel()
		}
	}
}

// Status returns the last cached system volume snapshot without blocking on subprocesses.
func (s *LinuxSystemVolume) Status() dj.SystemVolumeStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cached
}

// Refresh probes the OS mixer (re-discovering if previously unavailable) and returns fresh state.
func (s *LinuxSystemVolume) Refresh(ctx context.Context) dj.SystemVolumeStatus {
	s.mu.Lock()
	defer s.mu.Unlock()

	if !s.discovered || s.backend == "" {
		s.discoverLocked(ctx)
	}
	if s.backend == "" {
		s.cached = dj.SystemVolumeStatus{Available: false}
		return s.cached
	}

	st, err := s.readStateLocked(ctx)
	if err != nil {
		// Re-discover once in case a USB DAC or speaker was replugged.
		s.backend = ""
		s.discovered = false
		s.discoverLocked(ctx)
		if s.backend != "" {
			if st2, err2 := s.readStateLocked(ctx); err2 == nil {
				s.cached = st2
				return s.cached
			}
		}
		s.cached = dj.SystemVolumeStatus{Available: false}
		return s.cached
	}

	if st.VolumePercent > 0 && !st.Muted {
		s.lastNonZero = st.VolumePercent
	}
	s.cached = st
	return s.cached
}

// SetVolume sets the Raspberry Pi / host machine volume percentage (0-100).
func (s *LinuxSystemVolume) SetVolume(ctx context.Context, percent int) (dj.SystemVolumeStatus, error) {
	if percent < 0 {
		percent = 0
	} else if percent > 100 {
		percent = 100
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if !s.discovered || s.backend == "" {
		s.discoverLocked(ctx)
	}
	if s.backend == "" {
		return dj.SystemVolumeStatus{Available: false}, errors.New("no system audio mixer (amixer/wpctl/pactl) available on this host")
	}

	var err error
	switch s.backend {
	case "amixer":
		err = s.setALSAVolumeLocked(ctx, percent)
	case "wpctl":
		val := fmt.Sprintf("%.2f", float64(percent)/100.0)
		_, err = s.runCmd(ctx, "wpctl", "set-volume", "@DEFAULT_AUDIO_SINK@", val)
		if err == nil && percent > 0 {
			_, _ = s.runCmd(ctx, "wpctl", "set-mute", "@DEFAULT_AUDIO_SINK@", "0")
		}
	case "pactl":
		_, err = s.runCmd(ctx, "pactl", "set-sink-volume", "@DEFAULT_SINK@", fmt.Sprintf("%d%%", percent))
		if err == nil && percent > 0 {
			_, _ = s.runCmd(ctx, "pactl", "set-sink-mute", "@DEFAULT_SINK@", "0")
		}
	}
	if err != nil {
		return s.cached, fmt.Errorf("set system volume (%s): %w", s.backend, err)
	}

	if percent > 0 {
		s.lastNonZero = percent
	}
	if st, rerr := s.readStateLocked(ctx); rerr == nil {
		s.cached = st
	} else {
		s.cached.Available = true
		s.cached.VolumePercent = percent
		s.cached.Muted = percent == 0
	}
	return s.cached, nil
}

// SetMuted mutes or unmutes the Raspberry Pi / host machine audio mixer.
func (s *LinuxSystemVolume) SetMuted(ctx context.Context, muted bool) (dj.SystemVolumeStatus, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if !s.discovered || s.backend == "" {
		s.discoverLocked(ctx)
	}
	if s.backend == "" {
		return dj.SystemVolumeStatus{Available: false}, errors.New("no system audio mixer (amixer/wpctl/pactl) available on this host")
	}

	var err error
	switch s.backend {
	case "amixer":
		if s.hasSwitch {
			action := "unmute"
			if muted {
				action = "mute"
			}
			args := s.amixerPrefixLocked("-M", "sset", s.alsaControl, action)
			_, err = s.runCmd(ctx, "amixer", args...)
		} else {
			// Controls like Raspberry Pi PCM often lack a hardware mute switch; emulate via 0% / restore.
			if muted {
				if s.cached.VolumePercent > 0 {
					s.lastNonZero = s.cached.VolumePercent
				}
				err = s.setALSAVolumeLocked(ctx, 0)
			} else {
				restore := s.lastNonZero
				if restore <= 0 {
					restore = 85
				}
				err = s.setALSAVolumeLocked(ctx, restore)
			}
		}
	case "wpctl":
		flag := "0"
		if muted {
			flag = "1"
		}
		_, err = s.runCmd(ctx, "wpctl", "set-mute", "@DEFAULT_AUDIO_SINK@", flag)
	case "pactl":
		flag := "0"
		if muted {
			flag = "1"
		}
		_, err = s.runCmd(ctx, "pactl", "set-sink-mute", "@DEFAULT_SINK@", flag)
	}
	if err != nil {
		return s.cached, fmt.Errorf("set system mute (%s): %w", s.backend, err)
	}

	if st, rerr := s.readStateLocked(ctx); rerr == nil {
		if !s.hasSwitch && s.backend == "amixer" {
			st.Muted = muted
		}
		s.cached = st
	} else {
		s.cached.Muted = muted
	}
	return s.cached, nil
}

func (s *LinuxSystemVolume) amixerPrefixLocked(rest ...string) []string {
	if s.alsaCard != "" {
		return append([]string{"-c", s.alsaCard}, rest...)
	}
	return rest
}

func (s *LinuxSystemVolume) setALSAVolumeLocked(ctx context.Context, percent int) error {
	pctArg := fmt.Sprintf("%d%%", percent)
	if s.hasSwitch && percent > 0 {
		args := s.amixerPrefixLocked("-M", "sset", s.alsaControl, pctArg, "unmute")
		if _, err := s.runCmd(ctx, "amixer", args...); err == nil {
			return nil
		}
	}
	args := s.amixerPrefixLocked("-M", "sset", s.alsaControl, pctArg)
	_, err := s.runCmd(ctx, "amixer", args...)
	return err
}

func (s *LinuxSystemVolume) discoverLocked(ctx context.Context) {
	s.discovered = true
	s.backend = ""
	s.alsaCard = ""
	s.alsaControl = ""
	s.hasSwitch = false

	// 1. Prefer ALSA amixer (works reliably for headless systemd services on Raspberry Pi OS).
	if _, err := s.lookPath("amixer"); err == nil {
		if s.discoverALSALocked(ctx) {
			s.backend = "amixer"
			return
		}
	}

	// 2. Fallback: PipeWire wpctl (when running inside a desktop/user PipeWire session).
	if _, err := s.lookPath("wpctl"); err == nil {
		if out, err := s.runCmd(ctx, "wpctl", "get-volume", "@DEFAULT_AUDIO_SINK@"); err == nil && strings.Contains(out, "Volume:") {
			s.backend = "wpctl"
			return
		}
	}

	// 3. Fallback: PulseAudio pactl.
	if _, err := s.lookPath("pactl"); err == nil {
		if out, err := s.runCmd(ctx, "pactl", "get-sink-volume", "@DEFAULT_SINK@"); err == nil && strings.Contains(out, "%") {
			s.backend = "pactl"
			return
		}
	}
}

var (
	reSimpleControl  = regexp.MustCompile(`Simple mixer control '([^']+)'`)
	rePercent        = regexp.MustCompile(`\[(\d{1,3})%\]`)
	reSwitch         = regexp.MustCompile(`\[(on|off)\]`)
	reCardLine       = regexp.MustCompile(`(?m)^\s*(\d+)\s+\[([^\]]+)\]\s*:(.*)$`)
	reAsoundCard     = regexp.MustCompile(`(?m)(?:defaults\.(?:ctl|pcm)\.card|^\s*card)\s+"?([A-Za-z0-9_.-]+)"?|(?:plug)?hw:([A-Za-z0-9_.-]+)`)
	rePlaybackLimits = regexp.MustCompile(`Limits:\s*Playback\s+(-?\d+)\s*-\s*(-?\d+)`)
	reWpctlVol       = regexp.MustCompile(`Volume:\s*([0-9]+(?:\.[0-9]+)?)`)
	rePactlPct       = regexp.MustCompile(`(\d{1,3})%`)
)

type alsaCardInfo struct {
	Index string
	Short string
	Desc  string
}

type volumioALSAConfig struct {
	OutputDevice struct {
		Value string `json:"value"`
	} `json:"outputdevice"`
	Mixer struct {
		Value string `json:"value"`
	} `json:"mixer"`
	MixerType struct {
		Value string `json:"value"`
	} `json:"mixer_type"`
}

func (s *LinuxSystemVolume) readVolumioALSAConfig() (card string, mixer string) {
	data, err := s.readFile("/data/configuration/audio_interface/alsa_controller/config.json")
	if err != nil || len(data) == 0 {
		return "", ""
	}
	var cfg volumioALSAConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return "", ""
	}
	card = strings.TrimSpace(cfg.OutputDevice.Value)
	mixer = strings.TrimSpace(cfg.Mixer.Value)
	if strings.EqualFold(strings.TrimSpace(cfg.MixerType.Value), "None") {
		mixer = ""
	}
	return card, mixer
}

func (s *LinuxSystemVolume) readAsoundConfCard() string {
	for _, path := range []string{"/etc/asound.conf"} {
		data, err := s.readFile(path)
		if err != nil || len(data) == 0 {
			continue
		}
		if m := reAsoundCard.FindStringSubmatch(string(data)); len(m) >= 3 {
			if m[1] != "" {
				return m[1]
			}
			if m[2] != "" {
				return m[2]
			}
		}
	}
	return ""
}

func resolveCardRef(ref string, parsedCards []alsaCardInfo) string {
	ref = strings.TrimSpace(ref)
	for _, pc := range parsedCards {
		if pc.Index == ref || strings.EqualFold(pc.Short, ref) || strings.Contains(strings.ToLower(pc.Desc), strings.ToLower(ref)) {
			return pc.Index
		}
	}
	return ref
}

func parseProcAsoundCards(raw string) []alsaCardInfo {
	matches := reCardLine.FindAllStringSubmatch(raw, -1)
	cards := make([]alsaCardInfo, 0, len(matches))
	for _, m := range matches {
		if len(m) >= 4 {
			cards = append(cards, alsaCardInfo{
				Index: strings.TrimSpace(m[1]),
				Short: strings.TrimSpace(m[2]),
				Desc:  strings.TrimSpace(m[3]),
			})
		}
	}
	return cards
}

func isOnboardHDMI(c alsaCardInfo) bool {
	s := strings.ToLower(c.Short + " " + c.Desc)
	return strings.Contains(s, "vc4hdmi") || strings.Contains(s, "vc4-hdmi") || strings.Contains(s, "hdmi")
}

func isOnboardHeadphones(c alsaCardInfo) bool {
	s := strings.ToLower(c.Short + " " + c.Desc)
	return strings.Contains(s, "bcm2835") || strings.Contains(s, "headphone")
}

func isVirtualCard(c alsaCardInfo) bool {
	s := strings.ToLower(c.Short + " " + c.Desc)
	return strings.Contains(s, "loopback") || strings.Contains(s, "dummy")
}

func (s *LinuxSystemVolume) discoverALSALocked(ctx context.Context) bool {
	var parsedCards []alsaCardInfo
	if data, err := s.readFile("/proc/asound/cards"); err == nil {
		parsedCards = parseProcAsoundCards(string(data))
	}

	var volCard, volMixer string
	if s.prefCard == "" || s.prefControl == "" {
		volCard, volMixer = s.readVolumioALSAConfig()
	}

	// Build prioritized, deduplicated ALSA card candidate list:
	// 1. Explicit user flag/env override
	// 2. Volumio active outputdevice config (if present)
	// 3. /etc/asound.conf default card (if present)
	// 4. Dedicated external HAT Amps / DACs / USB audio (e.g. HiFiBerry Amp/DAC+)
	// 5. ALSA default ("") — catches SoftMaster / PipeWire / PulseAudio plugins
	// 6. Onboard Raspberry Pi 3.5mm Headphones
	// 7. Onboard HDMI
	var cards []string
	seen := make(map[string]bool)
	addCard := func(c string) {
		if !seen[c] {
			seen[c] = true
			cards = append(cards, c)
		}
	}

	if s.prefCard != "" {
		addCard(resolveCardRef(s.prefCard, parsedCards))
	} else {
		if volCard != "" {
			addCard(resolveCardRef(volCard, parsedCards))
		}
		if asoundCard := s.readAsoundConfCard(); asoundCard != "" {
			addCard(resolveCardRef(asoundCard, parsedCards))
		}

		// Tier 1: External HAT Amps / DACs / USB audio (HiFiBerry, IQaudio, Allo, USB DAC, etc.)
		for _, pc := range parsedCards {
			if !isVirtualCard(pc) && !isOnboardHDMI(pc) && !isOnboardHeadphones(pc) {
				addCard(pc.Index)
			}
		}
		// Tier 2: ALSA default (softvol / SoftMaster / desktop plugin)
		addCard("")
		// Tier 3: Onboard 3.5mm Headphones
		for _, pc := range parsedCards {
			if isOnboardHeadphones(pc) {
				addCard(pc.Index)
			}
		}
		// Tier 4: Onboard HDMI
		for _, pc := range parsedCards {
			if isOnboardHDMI(pc) {
				addCard(pc.Index)
			}
		}
		if len(parsedCards) == 0 {
			addCard("0")
			addCard("1")
			addCard("2")
		}
	}

	priorities := []string{"Digital", "Master", "SoftMaster", "Speaker", "Headphone", "PCM", "Line", "HDMI"}
	if volMixer != "" {
		priorities = append([]string{volMixer}, priorities...)
	}
	if s.prefControl != "" {
		priorities = append([]string{s.prefControl}, priorities...)
	}

	for _, card := range cards {
		args := []string{"scontrols"}
		if card != "" {
			args = []string{"-c", card, "scontrols"}
		}
		out, err := s.runCmd(ctx, "amixer", args...)
		if err != nil {
			continue
		}
		controls := parseSimpleControls(out)
		if len(controls) == 0 {
			continue
		}

		// Order controls by priority preference, then remaining controls.
		ordered := orderControlsByPriority(controls, priorities)
		for _, ctrl := range ordered {
			if s.prefControl != "" && !strings.EqualFold(ctrl, s.prefControl) {
				continue
			}
			getArgs := []string{"-M", "sget", ctrl}
			if card != "" {
				getArgs = []string{"-c", card, "-M", "sget", ctrl}
			}
			gout, gerr := s.runCmd(ctx, "amixer", getArgs...)
			if gerr != nil {
				continue
			}
			// Require a playback volume capability (skip capture-only / switch-only controls).
			if !strings.Contains(gout, "pvolume") && !rePercent.MatchString(gout) {
				continue
			}
			if strings.Contains(gout, "cvolume") && !strings.Contains(gout, "pvolume") {
				continue
			}
			// Skip 1-bit pad/boost controls (e.g. HiFiBerry PCM5122 "Analogue" Limits: Playback 0 - 1)
			// unless explicitly requested by the user.
			if s.prefControl == "" {
				if lim := rePlaybackLimits.FindStringSubmatch(gout); len(lim) == 3 {
					lo, _ := strconv.Atoi(lim[1])
					hi, _ := strconv.Atoi(lim[2])
					if hi-lo < 5 {
						continue
					}
				}
			}
			s.alsaCard = card
			s.alsaControl = ctrl
			s.hasSwitch = strings.Contains(gout, "pswitch") || reSwitch.MatchString(gout)
			return true
		}
	}
	return false
}

func parseSimpleControls(out string) []string {
	matches := reSimpleControl.FindAllStringSubmatch(out, -1)
	seen := make(map[string]struct{}, len(matches))
	res := make([]string, 0, len(matches))
	for _, m := range matches {
		if len(m) >= 2 {
			name := m[1]
			if _, ok := seen[name]; !ok {
				seen[name] = struct{}{}
				res = append(res, name)
			}
		}
	}
	return res
}

func orderControlsByPriority(controls, priorities []string) []string {
	var ordered []string
	used := make(map[string]bool, len(controls))
	for _, p := range priorities {
		for _, c := range controls {
			if !used[c] && strings.EqualFold(c, p) {
				ordered = append(ordered, c)
				used[c] = true
			}
		}
	}
	for _, c := range controls {
		if !used[c] {
			ordered = append(ordered, c)
		}
	}
	return ordered
}

func (s *LinuxSystemVolume) readStateLocked(ctx context.Context) (dj.SystemVolumeStatus, error) {
	switch s.backend {
	case "amixer":
		args := s.amixerPrefixLocked("-M", "sget", s.alsaControl)
		out, err := s.runCmd(ctx, "amixer", args...)
		if err != nil {
			return dj.SystemVolumeStatus{}, err
		}
		pct, muted, hasSw, ok := parseAmixerSget(out)
		if !ok {
			return dj.SystemVolumeStatus{}, errors.New("could not parse amixer percentage")
		}
		s.hasSwitch = hasSw || strings.Contains(out, "pswitch")
		label := s.alsaControl
		if s.alsaCard != "" {
			label = fmt.Sprintf("%s (card %s)", s.alsaControl, s.alsaCard)
		}
		return dj.SystemVolumeStatus{
			Available:     true,
			VolumePercent: pct,
			Muted:         muted,
			Control:       label,
			Backend:       "alsa",
		}, nil

	case "wpctl":
		out, err := s.runCmd(ctx, "wpctl", "get-volume", "@DEFAULT_AUDIO_SINK@")
		if err != nil {
			return dj.SystemVolumeStatus{}, err
		}
		m := reWpctlVol.FindStringSubmatch(out)
		if len(m) < 2 {
			return dj.SystemVolumeStatus{}, errors.New("could not parse wpctl volume")
		}
		f, err := strconv.ParseFloat(m[1], 64)
		if err != nil {
			return dj.SystemVolumeStatus{}, err
		}
		pct := int(math.Round(f * 100))
		if pct > 100 {
			pct = 100
		}
		muted := strings.Contains(strings.ToUpper(out), "MUTED") || pct == 0
		return dj.SystemVolumeStatus{
			Available:     true,
			VolumePercent: pct,
			Muted:         muted,
			Control:       "PipeWire Default",
			Backend:       "pipewire",
		}, nil

	case "pactl":
		out, err := s.runCmd(ctx, "pactl", "get-sink-volume", "@DEFAULT_SINK@")
		if err != nil {
			return dj.SystemVolumeStatus{}, err
		}
		m := rePactlPct.FindStringSubmatch(out)
		if len(m) < 2 {
			return dj.SystemVolumeStatus{}, errors.New("could not parse pactl volume")
		}
		pct, _ := strconv.Atoi(m[1])
		if pct > 100 {
			pct = 100
		}
		muteOut, _ := s.runCmd(ctx, "pactl", "get-sink-mute", "@DEFAULT_SINK@")
		muted := strings.Contains(strings.ToLower(muteOut), "yes") || pct == 0
		return dj.SystemVolumeStatus{
			Available:     true,
			VolumePercent: pct,
			Muted:         muted,
			Control:       "PulseAudio Default",
			Backend:       "pulseaudio",
		}, nil

	default:
		return dj.SystemVolumeStatus{Available: false}, errors.New("no system volume backend")
	}
}

func parseAmixerSget(out string) (pct int, muted bool, hasSwitch bool, ok bool) {
	pctMatches := rePercent.FindAllStringSubmatch(out, -1)
	if len(pctMatches) == 0 {
		return 0, false, false, false
	}
	var sum int
	for _, m := range pctMatches {
		v, _ := strconv.Atoi(m[1])
		sum += v
	}
	pct = int(math.Round(float64(sum) / float64(len(pctMatches))))
	if pct < 0 {
		pct = 0
	} else if pct > 100 {
		pct = 100
	}

	swMatches := reSwitch.FindAllStringSubmatch(out, -1)
	if len(swMatches) > 0 {
		hasSwitch = true
		allOff := true
		for _, m := range swMatches {
			if m[1] == "on" {
				allOff = false
				break
			}
		}
		muted = allOff
	} else {
		muted = pct == 0
	}
	return pct, muted, hasSwitch, true
}
