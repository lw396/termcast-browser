package serve

import (
	"cmp"
	"context"
	"sync"

	"github.com/lw396/termcast-browser/internal/media"
	"github.com/lw396/termcast-browser/internal/protocol"
	"github.com/lw396/termcast-browser/internal/transport"
)

type sessionStatusSpec struct {
	sess             transport.Session
	codec            media.Codec
	enc              media.Encoder
	bitrateCtrl      *media.BitrateController
	quality          media.QualityPreset
	onQualityChanged func(media.QualityPreset)
	cdpProxyAddr     string
	profileDir       string
}

type sessionStatusTracker struct {
	sess             transport.Session
	codec            media.Codec
	enc              media.Encoder
	bitrateCtrl      *media.BitrateController
	bitrateSetter    media.BitrateSetter
	onQualityChanged func(media.QualityPreset)
	cdpProxyAddr     string
	profileDir       string

	mu      sync.Mutex
	quality media.QualityPreset

	sendMu   sync.Mutex
	lastSent protocol.SessionStatus
	hasSent  bool
}

func newSessionStatusTracker(spec sessionStatusSpec) *sessionStatusTracker {
	quality, err := media.ParseQualityPreset(string(spec.quality))
	if err != nil {
		quality = media.QualityBalanced
	}
	setter, _ := spec.enc.(media.BitrateSetter)
	return &sessionStatusTracker{
		sess:             spec.sess,
		codec:            spec.codec,
		enc:              spec.enc,
		bitrateCtrl:      spec.bitrateCtrl,
		bitrateSetter:    setter,
		onQualityChanged: spec.onQualityChanged,
		cdpProxyAddr:     spec.cdpProxyAddr,
		profileDir:       spec.profileDir,
		quality:          quality,
	}
}

func (t *sessionStatusTracker) snapshot() protocol.SessionStatus {
	t.mu.Lock()
	quality := t.quality
	t.mu.Unlock()

	encoder := string(t.codec)
	if provider, ok := t.enc.(media.ActiveEncoderProvider); ok {
		encoder = cmp.Or(provider.ActiveEncoder(), encoder)
	}
	var bitrateKbps int
	if t.bitrateCtrl != nil {
		bitrateKbps = t.bitrateCtrl.TargetKbps()
	}

	return protocol.SessionStatus{
		Codec:        string(t.codec),
		Encoder:      encoder,
		BitrateKbps:  bitrateKbps,
		Quality:      string(quality),
		CDPProxyAddr: t.cdpProxyAddr,
		ProfileDir:   t.profileDir,
	}
}

func (t *sessionStatusTracker) emitInitial(ctx context.Context) error {
	t.sendMu.Lock()
	defer t.sendMu.Unlock()

	status := t.snapshot()
	if err := t.sendLocked(ctx, status); err != nil {
		return err
	}
	t.lastSent = status
	t.hasSent = true
	return nil
}

func (t *sessionStatusTracker) emitIfChanged(ctx context.Context) error {
	t.sendMu.Lock()
	defer t.sendMu.Unlock()

	status := t.snapshot()
	if t.hasSent && status == t.lastSent {
		return nil
	}
	if err := t.sendLocked(ctx, status); err != nil {
		return err
	}
	t.lastSent = status
	t.hasSent = true
	return nil
}

func (t *sessionStatusTracker) applyStreamSettings(ctx context.Context, settings protocol.StreamSettings) error {
	preset, err := media.ParseQualityPreset(settings.Quality)
	if err != nil {
		return nil
	}

	t.mu.Lock()
	t.quality = preset
	t.mu.Unlock()
	if t.onQualityChanged != nil {
		t.onQualityChanged(preset)
	}

	if t.bitrateCtrl != nil {
		if target, changed := t.bitrateCtrl.SetQuality(preset); changed && t.bitrateSetter != nil {
			t.bitrateSetter.SetBitrate(target)
		}
	}
	return t.emitIfChanged(ctx)
}

func (t *sessionStatusTracker) sendLocked(ctx context.Context, status protocol.SessionStatus) error {
	return t.sess.SendControl(ctx, protocol.ControlMessage{
		Type:          protocol.MessageTypeSessionStatus,
		SessionStatus: &status,
	})
}
