package media_test

import (
	"testing"
	"time"

	"github.com/lw396/termcast-browser/internal/media"
)

func TestTierLadderAutoFastLinkColdStartSelectsUltraHiDPI(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	ladder := media.NewTierLadder(media.TierLadderConfig{
		Quality: media.QualityAuto,
		Width:   2560,
		Height:  1440,
		Now:     func() time.Time { return now },
	})

	// First feedback sample from fast LAN/Tailscale snaps immediately without waiting UpHold.
	profile, changed := ladder.Evaluate(media.TierInput{
		BWE: media.BWESnapshot{
			EstimatedKbps: 16000,
			RTTMs:         3.5,
			MinRTTMs:      3.0,
			LinkState:     media.LinkStateFast,
			HasFeedback:   true,
		},
		Width:    2560,
		Height:   1440,
		EncodeMs: 6.0,
	})
	if !changed {
		t.Fatal("expected cold-start on fast link to trigger tier transition")
	}
	if profile.Tier != media.TierUltra {
		t.Fatalf("Tier = %q, want %q", profile.Tier, media.TierUltra)
	}
	if !profile.PreferFullChroma {
		t.Fatal("PreferFullChroma = false on ultra tier, want true (4:4:4)")
	}
	if profile.BitrateKbps < 12000 || profile.BitrateKbps > 20000 {
		t.Fatalf("HiDPI ultra BitrateKbps = %d, want in [12000, 20000]", profile.BitrateKbps)
	}
	if profile.CRF <= 0 || profile.CRF > 16 {
		t.Fatalf("ultra CRF = %d, want <= 16", profile.CRF)
	}
	if profile.VBVBufMultiplier < 2.5 {
		t.Fatalf("ultra VBVBufMultiplier = %.2f, want >= 2.5", profile.VBVBufMultiplier)
	}
}

func TestTierLadderSustainedCongestionStepDownAndRecovery(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	ladder := media.NewTierLadder(media.TierLadderConfig{
		Quality:  media.QualityAuto,
		Width:    2560,
		Height:   1440,
		DownHold: 1500 * time.Millisecond,
		UpHold:   5 * time.Second,
		Cooldown: 2 * time.Second,
		Now:      func() time.Time { return now },
	})

	fastSnap := media.BWESnapshot{
		EstimatedKbps: 18000,
		RTTMs:         4.0,
		MinRTTMs:      3.0,
		LinkState:     media.LinkStateFast,
		HasFeedback:   true,
	}
	p, changed := ladder.Evaluate(media.TierInput{BWE: fastSnap, Width: 2560, Height: 1440, EncodeMs: 8})
	if !changed || p.Tier != media.TierUltra {
		t.Fatalf("cold start = (%+v, %v), want ultra", p, changed)
	}

	// Sustained congestion to 800 kbps: must hold for DownHold before dropping.
	congestedSnap := media.BWESnapshot{
		EstimatedKbps: 800,
		RTTMs:         95.0,
		MinRTTMs:      4.0,
		LinkState:     media.LinkStateCongested,
		Overusing:     true,
		HasFeedback:   true,
	}
	now = now.Add(500 * time.Millisecond)
	if _, ch := ladder.Evaluate(media.TierInput{BWE: congestedSnap, Width: 2560, Height: 1440, EncodeMs: 8}); ch {
		t.Fatal("dropped tier before DownHold elapsed")
	}
	now = now.Add(1600 * time.Millisecond)
	p, changed = ladder.Evaluate(media.TierInput{BWE: congestedSnap, Width: 2560, Height: 1440, EncodeMs: 8})
	if !changed {
		t.Fatal("expected step-down after sustained congestion past DownHold")
	}
	if p.Tier != media.TierLow {
		t.Fatalf("step-down Tier = %q, want %q", p.Tier, media.TierLow)
	}
	if p.PreferFullChroma {
		t.Fatal("PreferFullChroma = true on low tier, want false (allow 4:2:0 HW)")
	}
	if p.BitrateKbps > 800 {
		t.Fatalf("congested BitrateKbps = %d, want <= 800", p.BitrateKbps)
	}

	// Bandwidth recovers: must hold for UpHold before climbing back.
	now = now.Add(2 * time.Second)
	if _, ch := ladder.Evaluate(media.TierInput{BWE: fastSnap, Width: 2560, Height: 1440, EncodeMs: 8}); ch {
		t.Fatal("climbed tier before UpHold elapsed")
	}
	now = now.Add(5100 * time.Millisecond)
	p, changed = ladder.Evaluate(media.TierInput{BWE: fastSnap, Width: 2560, Height: 1440, EncodeMs: 8})
	if !changed {
		t.Fatal("expected recovery step-up after UpHold")
	}
	if p.Tier != media.TierUltra || !p.PreferFullChroma || p.BitrateKbps < 12000 {
		t.Fatalf("recovered profile = %+v, want ultra 4:4:4 >= 12000 kbps", p)
	}
}

func TestTierLadderHysteresisPreventsBoundaryOscillationAndThrashing(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	ladder := media.NewTierLadder(media.TierLadderConfig{
		Quality:          media.QualityAuto,
		Width:            1920,
		Height:           1080,
		DownHold:         1500 * time.Millisecond,
		UpHold:           6 * time.Second,
		Cooldown:         2 * time.Second,
		HysteresisMargin: 0.15,
		Now:              func() time.Time { return now },
	})

	// Cold-start into high tier at 5500 kbps.
	p, changed := ladder.Evaluate(media.TierInput{
		BWE: media.BWESnapshot{
			EstimatedKbps: 5500,
			RTTMs:         12,
			MinRTTMs:      10,
			LinkState:     media.LinkStateNormal,
			HasFeedback:   true,
		},
		Width:    1920,
		Height:   1080,
		EncodeMs: 7,
	})
	if !changed || p.Tier != media.TierHigh {
		t.Fatalf("cold start = (%+v, %v), want high", p, changed)
	}

	// Oscillate around the high<->ultra boundary (8800 +/- 12%) and brief dips below 3200: zero transitions!
	transitions := 0
	samples := []media.BWESnapshot{
		{EstimatedKbps: 9600, RTTMs: 8, MinRTTMs: 6, LinkState: media.LinkStateFast, HasFeedback: true},
		{EstimatedKbps: 8000, RTTMs: 9, MinRTTMs: 6, LinkState: media.LinkStateFast, HasFeedback: true},
		{EstimatedKbps: 9800, RTTMs: 8, MinRTTMs: 6, LinkState: media.LinkStateFast, HasFeedback: true},
		{EstimatedKbps: 3000, RTTMs: 25, MinRTTMs: 6, LinkState: media.LinkStateNormal, HasFeedback: true}, // brief 400ms dip
		{EstimatedKbps: 5500, RTTMs: 10, MinRTTMs: 6, LinkState: media.LinkStateNormal, HasFeedback: true},
		{EstimatedKbps: 11500, RTTMs: 6, MinRTTMs: 6, LinkState: media.LinkStateFast, HasFeedback: true}, // brief 400ms spike
		{EstimatedKbps: 7800, RTTMs: 10, MinRTTMs: 6, LinkState: media.LinkStateNormal, HasFeedback: true},
	}
	for range 10 {
		for _, snap := range samples {
			now = now.Add(400 * time.Millisecond)
			if _, ch := ladder.Evaluate(media.TierInput{BWE: snap, Width: 1920, Height: 1080, EncodeMs: 7}); ch {
				transitions++
			}
		}
	}
	if transitions != 0 {
		t.Fatalf("boundary jitter triggered %d tier transitions, want 0", transitions)
	}
	if ladder.Current().Tier != media.TierHigh {
		t.Fatalf("final Tier = %q, want high", ladder.Current().Tier)
	}
}

func TestTierLadderCPUGuardrailFallbacksAndBackoffPreventsFlapping(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	ladder := media.NewTierLadder(media.TierLadderConfig{
		Quality:        media.QualityAuto,
		Width:          2560,
		Height:         1440,
		EncodeBudgetMs: 25.0,
		CPUHold:        2 * time.Second,
		CPURecoverHold: 10 * time.Second,
		Cooldown:       1 * time.Second,
		Now:            func() time.Time { return now },
	})

	fastSnap := media.BWESnapshot{
		EstimatedKbps: 18000,
		RTTMs:         3.0,
		MinRTTMs:      3.0,
		LinkState:     media.LinkStateFast,
		HasFeedback:   true,
	}
	p, _ := ladder.Evaluate(media.TierInput{BWE: fastSnap, Width: 2560, Height: 1440, EncodeMs: 10})
	if p.Tier != media.TierUltra || !p.PreferFullChroma {
		t.Fatalf("initial = %+v, want ultra 4:4:4", p)
	}

	// Single brief spike (500ms) must not trip CPU guardrail.
	now = now.Add(500 * time.Millisecond)
	if _, ch := ladder.Evaluate(media.TierInput{BWE: fastSnap, Width: 2560, Height: 1440, EncodeMs: 32}); ch {
		t.Fatal("brief EncodeMs spike tripped CPU guardrail prematurely")
	}
	now = now.Add(500 * time.Millisecond)
	if _, ch := ladder.Evaluate(media.TierInput{BWE: fastSnap, Width: 2560, Height: 1440, EncodeMs: 12}); ch {
		t.Fatal("unexpected change after brief spike resolved")
	}

	// Sustained high EncodeMs (> 25ms for >= 2s) forces 4:2:0 fallback / balanced cap.
	now = now.Add(500 * time.Millisecond)
	ladder.Evaluate(media.TierInput{BWE: fastSnap, Width: 2560, Height: 1440, EncodeMs: 30})
	now = now.Add(2100 * time.Millisecond)
	p, changed := ladder.Evaluate(media.TierInput{BWE: fastSnap, Width: 2560, Height: 1440, EncodeMs: 31})
	if !changed {
		t.Fatal("expected CPU guardrail fallback after sustained high EncodeMs")
	}
	if p.PreferFullChroma {
		t.Fatal("PreferFullChroma = true under CPU pressure, want false (4:2:0 fallback)")
	}
	if p.Tier != media.TierBalanced {
		t.Fatalf("CPU-constrained Tier = %q, want %q", p.Tier, media.TierBalanced)
	}

	// After switching to HW, EncodeMs drops to 4ms; recovery must wait CPURecoverHold (10s).
	now = now.Add(5 * time.Second)
	if _, ch := ladder.Evaluate(media.TierInput{BWE: fastSnap, Width: 2560, Height: 1440, EncodeMs: 4}); ch {
		t.Fatal("recovered from CPU guardrail before CPURecoverHold")
	}
	now = now.Add(10500 * time.Millisecond)
	p, changed = ladder.Evaluate(media.TierInput{BWE: fastSnap, Width: 2560, Height: 1440, EncodeMs: 4})
	if !changed || !p.PreferFullChroma {
		t.Fatalf("after CPURecoverHold expected recovery to 4:4:4, got (%+v, %v)", p, changed)
	}

	// If CPU immediately overloads a second time, backoff doubles hold (20s) so it does not bounce every 10s.
	now = now.Add(500 * time.Millisecond)
	ladder.Evaluate(media.TierInput{BWE: fastSnap, Width: 2560, Height: 1440, EncodeMs: 33})
	now = now.Add(2100 * time.Millisecond)
	p, changed = ladder.Evaluate(media.TierInput{BWE: fastSnap, Width: 2560, Height: 1440, EncodeMs: 34})
	if !changed || p.PreferFullChroma {
		t.Fatalf("second CPU overload = (%+v, %v), want 4:2:0 fallback", p, changed)
	}
	now = now.Add(12 * time.Second)
	if _, ch := ladder.Evaluate(media.TierInput{BWE: fastSnap, Width: 2560, Height: 1440, EncodeMs: 4}); ch {
		t.Fatal("second CPU recovery ignored backoff window and flapped early")
	}
}

func TestTierLadderManualPresetsEnforceBoundsAndLiveSwitching(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	fastSnap := media.BWESnapshot{
		EstimatedKbps: 20000,
		RTTMs:         2.0,
		MinRTTMs:      2.0,
		LinkState:     media.LinkStateFast,
		HasFeedback:   true,
	}
	congestedSnap := media.BWESnapshot{
		EstimatedKbps: 1000,
		RTTMs:         120.0,
		MinRTTMs:      20.0,
		LinkState:     media.LinkStateCongested,
		Overusing:     true,
		HasFeedback:   true,
	}

	t.Run("LowCapsOnFastLAN", func(t *testing.T) {
		ladder := media.NewTierLadder(media.TierLadderConfig{
			Quality: media.QualityLow,
			Width:   2560,
			Height:  1440,
			Now:     func() time.Time { return now },
		})
		p, _ := ladder.Evaluate(media.TierInput{BWE: fastSnap, Width: 2560, Height: 1440, EncodeMs: 5})
		if p.Tier != media.TierLow || p.BitrateKbps > 2500 || p.PreferFullChroma {
			t.Fatalf("low on fast LAN = %+v, want TierLow <= 2500 kbps and 4:2:0", p)
		}
	})

	t.Run("BalancedCapsOnFastLAN", func(t *testing.T) {
		ladder := media.NewTierLadder(media.TierLadderConfig{
			Quality: media.QualityBalanced,
			Width:   2560,
			Height:  1440,
			Now:     func() time.Time { return now },
		})
		p, _ := ladder.Evaluate(media.TierInput{BWE: fastSnap, Width: 2560, Height: 1440, EncodeMs: 5})
		if p.Tier != media.TierBalanced || p.BitrateKbps > 6000 || p.PreferFullChroma {
			t.Fatalf("balanced on fast LAN = %+v, want TierBalanced <= 6000 kbps and 4:2:0", p)
		}
	})

	t.Run("HighKeepsFullChromaOnNetworkDropUntilSevereCPU", func(t *testing.T) {
		clk := now
		ladder := media.NewTierLadder(media.TierLadderConfig{
			Quality:        media.QualityHigh,
			Width:          1920,
			Height:         1080,
			DownHold:       1500 * time.Millisecond,
			EncodeBudgetMs: 25.0,
			CPUHold:        2 * time.Second,
			Now:            func() time.Time { return clk },
		})
		ladder.Evaluate(media.TierInput{BWE: fastSnap, Width: 1920, Height: 1080, EncodeMs: 10})

		// Network congestion steps bitrate down but preserves 4:4:4 preference in high preset.
		clk = clk.Add(500 * time.Millisecond)
		ladder.Evaluate(media.TierInput{BWE: congestedSnap, Width: 1920, Height: 1080, EncodeMs: 10})
		clk = clk.Add(2 * time.Second)
		p, changed := ladder.Evaluate(media.TierInput{BWE: congestedSnap, Width: 1920, Height: 1080, EncodeMs: 10})
		if !changed {
			t.Fatal("expected high preset to reduce bitrate under sustained congestion")
		}
		if !p.PreferFullChroma {
			t.Fatal("high preset dropped 4:4:4 on network congestion alone, want PreferFullChroma=true")
		}
		if p.BitrateKbps > 1000 {
			t.Fatalf("high preset bitrate under 1000 kbps congestion = %d, want <= 1000", p.BitrateKbps)
		}

		// Moderate CPU (28ms) stays 4:4:4 in high preset; severe CPU (> 37.5ms sustained) falls back to 4:2:0.
		clk = clk.Add(2500 * time.Millisecond)
		p, _ = ladder.Evaluate(media.TierInput{BWE: fastSnap, Width: 1920, Height: 1080, EncodeMs: 28})
		if !p.PreferFullChroma {
			t.Fatal("high preset dropped 4:4:4 on moderate 28ms encode time")
		}
		clk = clk.Add(500 * time.Millisecond)
		ladder.Evaluate(media.TierInput{BWE: fastSnap, Width: 1920, Height: 1080, EncodeMs: 42})
		clk = clk.Add(2200 * time.Millisecond)
		p, changed = ladder.Evaluate(media.TierInput{BWE: fastSnap, Width: 1920, Height: 1080, EncodeMs: 44})
		if !changed || p.PreferFullChroma {
			t.Fatalf("high preset under severe sustained 44ms encode = (%+v, %v), want 4:2:0 fallback", p, changed)
		}
	})

	t.Run("LiveSwitchAppliesImmediately", func(t *testing.T) {
		ladder := media.NewTierLadder(media.TierLadderConfig{
			Quality:  media.QualityLow,
			Width:    2560,
			Height:   1440,
			Cooldown: 10 * time.Second,
			Now:      func() time.Time { return now },
		})
		ladder.Evaluate(media.TierInput{BWE: fastSnap, Width: 2560, Height: 1440, EncodeMs: 5})

		// Switching low -> auto on fast LAN immediately unlocks ultra 4:4:4 despite cooldown.
		p, changed := ladder.SetQuality(media.QualityAuto, fastSnap)
		if !changed || p.Tier != media.TierUltra || !p.PreferFullChroma {
			t.Fatalf("SetQuality(auto) = (%+v, %v), want ultra 4:4:4 immediately", p, changed)
		}
		// Switching auto -> low immediately caps back down.
		p, changed = ladder.SetQuality(media.QualityLow, fastSnap)
		if !changed || p.Tier != media.TierLow || p.PreferFullChroma || p.BitrateKbps > 2500 {
			t.Fatalf("SetQuality(low) = (%+v, %v), want low 4:2:0 immediately", p, changed)
		}
	})
}

func TestTierLadderTransportUpgradeReArmsFastColdStart(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	ladder := media.NewTierLadder(media.TierLadderConfig{
		Quality: media.QualityAuto,
		Width:   2560,
		Height:  1440,
		UpHold:  8 * time.Second,
		Now:     func() time.Time { return now },
	})

	// Initial SSH link is slow (1800 kbps, 60ms RTT) -> balanced.
	p, _ := ladder.Evaluate(media.TierInput{
		BWE: media.BWESnapshot{
			EstimatedKbps: 1800,
			RTTMs:         60,
			MinRTTMs:      55,
			LinkState:     media.LinkStateNormal,
			HasFeedback:   true,
		},
		Width:    2560,
		Height:   1440,
		EncodeMs: 5,
	})
	if p.Tier != media.TierBalanced {
		t.Fatalf("initial SSH Tier = %q, want balanced", p.Tier)
	}

	// Hot upgrade to QUIC re-arms cold-start so the first fast RTT sample jumps straight to ultra.
	now = now.Add(200 * time.Millisecond)
	ladder.OnTransportUpgrade()
	now = now.Add(100 * time.Millisecond)
	p, changed := ladder.Evaluate(media.TierInput{
		BWE: media.BWESnapshot{
			EstimatedKbps: 16000,
			RTTMs:         3.0,
			MinRTTMs:      3.0,
			LinkState:     media.LinkStateFast,
			HasFeedback:   true,
		},
		Width:    2560,
		Height:   1440,
		EncodeMs: 5,
	})
	if !changed || p.Tier != media.TierUltra || !p.PreferFullChroma {
		t.Fatalf("post-QUIC upgrade = (%+v, %v), want immediate ultra 4:4:4", p, changed)
	}
}
