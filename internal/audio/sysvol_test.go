package audio

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestLinuxSystemVolumeMultiCardPi4ALSA(t *testing.T) {
	// Simulates a Raspberry Pi 4 where card 0/1 are HDMI (no mixer controls)
	// and card 2 is bcm2835 Headphones with a Headphone control.
	curVol := 45
	curMuted := false

	sv := &LinuxSystemVolume{
		lastNonZero: 85,
		lookPath: func(file string) (string, error) {
			if file == "amixer" {
				return "/usr/bin/amixer", nil
			}
			return "", errors.New("not found")
		},
		readFile: func(name string) ([]byte, error) {
			if name == "/proc/asound/cards" {
				return []byte(" 0 [vc4hdmi0       ]: vc4-hdmi - vc4-hdmi-0\n 1 [vc4hdmi1       ]: vc4-hdmi - vc4-hdmi-1\n 2 [Headphones     ]: bcm2835_headpho - bcm2835 Headphones\n"), nil
			}
			return nil, errors.New("no file")
		},
		runCmd: func(ctx context.Context, name string, args ...string) (string, error) {
			joined := strings.Join(args, " ")
			switch {
			case joined == "scontrols" || joined == "-c 0 scontrols" || joined == "-c 1 scontrols":
				return "", nil
			case joined == "-c 2 scontrols":
				return "Simple mixer control 'Headphone',0\n", nil
			case joined == "-c 2 -M sget Headphone":
				sw := "on"
				if curMuted {
					sw = "off"
				}
				return fmt.Sprintf("Simple mixer control 'Headphone',0\n  Capabilities: pvolume pvolume-joined pswitch pswitch-joined\n  Mono: Playback -1200 [%d%%] [-12.00dB] [%s]\n", curVol, sw), nil
			case strings.HasPrefix(joined, "-c 2 -M sset Headphone "):
				rest := strings.TrimPrefix(joined, "-c 2 -M sset Headphone ")
				if rest == "mute" {
					curMuted = true
					return "", nil
				}
				if rest == "unmute" {
					curMuted = false
					return "", nil
				}
				var pct int
				_, _ = fmt.Sscanf(rest, "%d%%", &pct)
				curVol = pct
				if strings.Contains(rest, "unmute") {
					curMuted = false
				}
				return "", nil
			default:
				return "", fmt.Errorf("unexpected cmd: %s %s", name, joined)
			}
		},
	}

	ctx := context.Background()
	st := sv.Refresh(ctx)
	if !st.Available || st.VolumePercent != 45 || st.Muted || st.Backend != "alsa" || !strings.Contains(st.Control, "Headphone") {
		t.Fatalf("unexpected initial Pi system volume status: %+v", st)
	}

	st, err := sv.SetVolume(ctx, 92)
	if err != nil {
		t.Fatalf("SetVolume failed: %v", err)
	}
	if st.VolumePercent != 92 || st.Muted {
		t.Fatalf("expected 92%% unmuted, got %+v", st)
	}

	st, err = sv.SetMuted(ctx, true)
	if err != nil {
		t.Fatalf("SetMuted(true) failed: %v", err)
	}
	if !st.Muted {
		t.Fatalf("expected muted=true, got %+v", st)
	}

	st, err = sv.SetMuted(ctx, false)
	if err != nil {
		t.Fatalf("SetMuted(false) failed: %v", err)
	}
	if st.Muted || st.VolumePercent != 92 {
		t.Fatalf("expected unmuted 92%%, got %+v", st)
	}
}

func TestLinuxSystemVolumeSwitchlessPCMAndWpctlFallback(t *testing.T) {
	// Test ALSA PCM control without pswitch (mute emulates 0% / restore).
	curVol := 70
	sv := &LinuxSystemVolume{
		lastNonZero: 70,
		lookPath: func(file string) (string, error) {
			if file == "amixer" {
				return "/usr/bin/amixer", nil
			}
			return "", errors.New("not found")
		},
		readFile: func(name string) ([]byte, error) { return nil, errors.New("none") },
		runCmd: func(ctx context.Context, name string, args ...string) (string, error) {
			joined := strings.Join(args, " ")
			switch {
			case joined == "scontrols":
				return "Simple mixer control 'PCM',0\n", nil
			case joined == "-M sget PCM":
				return fmt.Sprintf("Simple mixer control 'PCM',0\n  Capabilities: pvolume\n  Front Left: Playback [%d%%]\n  Front Right: Playback [%d%%]\n", curVol, curVol), nil
			case strings.HasPrefix(joined, "-M sset PCM "):
				rest := strings.TrimPrefix(joined, "-M sset PCM ")
				_, _ = fmt.Sscanf(rest, "%d%%", &curVol)
				return "", nil
			default:
				return "", errors.New("unexpected")
			}
		},
	}

	ctx := context.Background()
	st := sv.Refresh(ctx)
	if !st.Available || st.VolumePercent != 70 {
		t.Fatalf("unexpected PCM status: %+v", st)
	}
	st, err := sv.SetMuted(ctx, true)
	if err != nil || !st.Muted || st.VolumePercent != 0 {
		t.Fatalf("expected switchless mute -> 0%%, got %+v err=%v", st, err)
	}
	st, err = sv.SetMuted(ctx, false)
	if err != nil || st.Muted || st.VolumePercent != 70 {
		t.Fatalf("expected switchless unmute -> restored 70%%, got %+v err=%v", st, err)
	}

	// Test PipeWire wpctl fallback when amixer isn't installed.
	wpVol := 0.55
	wpMuted := false
	sv2 := &LinuxSystemVolume{
		lookPath: func(file string) (string, error) {
			if file == "wpctl" {
				return "/usr/bin/wpctl", nil
			}
			return "", errors.New("not found")
		},
		readFile: func(name string) ([]byte, error) { return nil, errors.New("none") },
		runCmd: func(ctx context.Context, name string, args ...string) (string, error) {
			if name != "wpctl" {
				return "", errors.New("unexpected")
			}
			switch args[0] {
			case "get-volume":
				if wpMuted {
					return fmt.Sprintf("Volume: %.2f [MUTED]\n", wpVol), nil
				}
				return fmt.Sprintf("Volume: %.2f\n", wpVol), nil
			case "set-volume":
				_, _ = fmt.Sscanf(args[2], "%f", &wpVol)
				return "", nil
			case "set-mute":
				wpMuted = args[2] == "1"
				return "", nil
			}
			return "", nil
		},
	}
	st2 := sv2.Refresh(ctx)
	if !st2.Available || st2.Backend != "pipewire" || st2.VolumePercent != 55 {
		t.Fatalf("unexpected wpctl status: %+v", st2)
	}
	st2, err = sv2.SetVolume(ctx, 100)
	if err != nil || st2.VolumePercent != 100 {
		t.Fatalf("wpctl SetVolume failed: %+v err=%v", st2, err)
	}
}
