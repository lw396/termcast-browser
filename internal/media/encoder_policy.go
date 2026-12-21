package media

import (
	"cmp"
	"context"
)

type ChromaSubsampling string

const (
	ChromaNone ChromaSubsampling = ""
	Chroma444  ChromaSubsampling = "4:4:4"
	Chroma420  ChromaSubsampling = "4:2:0"
)

type ActiveChromaProvider interface {
	ActiveChroma() ChromaSubsampling
}

type QualitySetter interface {
	SetQuality(preset QualityPreset)
}

type ChromaPreference uint8

const (
	ChromaPrefDefault ChromaPreference = iota
	ChromaPref444
	ChromaPref420
)

type EncoderSelectionInput struct {
	Codec            Codec
	Quality          QualityPreset
	ChromaPreference ChromaPreference
	HWAccel          HWAccelMode
	HWProbe          HWProbeResult
	HWFailed         bool
	SWFailed         bool
}

type EncoderSelection struct {
	Encoder     string
	VAAPIDevice string
	UsingHW     bool
	Chroma      ChromaSubsampling
}

func ChromaForEncoder(encoder string) ChromaSubsampling {
	switch encoder {
	case swEncoderH264:
		return Chroma444
	case hwEncoderVideoToolbox, hwEncoderNVENC, hwEncoderVAAPI, swEncoderVP8:
		return Chroma420
	default:
		return ChromaNone
	}
}

func ShouldProbeHardware(codec Codec, hwMode HWAccelMode, quality QualityPreset) bool {
	if codec != CodecH264 || hwMode != HWAccelAuto {
		return false
	}
	return quality != QualityHigh && quality != QualityAuto
}

func SelectEncoder(in EncoderSelectionInput) EncoderSelection {
	if in.Codec == CodecRaw {
		return EncoderSelection{Encoder: string(CodecRaw), Chroma: ChromaNone}
	}

	codec := cmp.Or(in.Codec, DefaultCodec)
	swEnc := softwareEncoderForCodec(codec)
	hwReady := codec == CodecH264 && in.HWAccel == HWAccelAuto && !in.HWFailed && in.HWProbe.Selected != ""

	prefer444 := in.Quality == QualityHigh || in.Quality == QualityAuto
	switch in.ChromaPreference {
	case ChromaPref444:
		prefer444 = true
	case ChromaPref420:
		prefer444 = false
	}
	useHW := hwReady && (!prefer444 || in.SWFailed)
	if useHW {
		return EncoderSelection{
			Encoder:     in.HWProbe.Selected,
			VAAPIDevice: in.HWProbe.VAAPIDevice,
			UsingHW:     true,
			Chroma:      ChromaForEncoder(in.HWProbe.Selected),
		}
	}
	return EncoderSelection{
		Encoder: swEnc,
		UsingHW: false,
		Chroma:  ChromaForEncoder(swEnc),
	}
}

func softwareEncoderForCodec(codec Codec) string {
	spec, err := lookupCodecSpec(codec)
	if err != nil {
		return swEncoderH264
	}
	return spec.softwareEncoder
}

func (e *FFmpegEncoder) useSoftware420Locked() bool {
	return e.videoEncoder == swEncoderH264 && e.chromaPref == ChromaPref420
}

func (e *FFmpegEncoder) ActiveChroma() ChromaSubsampling {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.useSoftware420Locked() {
		return Chroma420
	}
	return ChromaForEncoder(e.videoEncoder)
}

func (e *FFmpegEncoder) SetQuality(preset QualityPreset) {
	parsed, err := ParseQualityPreset(string(preset))
	if err != nil {
		return
	}
	e.updatePolicyAndProbe(func() bool {
		e.cfg.Quality = parsed
		if e.profileCRF != 0 || e.vbvBufMultiplier != 0 || e.chromaPref != ChromaPrefDefault {
			e.profileCRF = 0
			e.vbvBufMultiplier = 0
			e.policyDirty = true
		}
		e.chromaPref = ChromaPrefDefault
		return !e.hwProbed && !e.hwFailed && ShouldProbeHardware(e.cfg.Codec, e.cfg.HWAccel, parsed)
	})
}

func (e *FFmpegEncoder) ApplyEncoderProfile(profile EncoderProfile) {
	wantPref := ChromaPref420
	if profile.PreferFullChroma {
		wantPref = ChromaPref444
	}
	e.updatePolicyAndProbe(func() bool {
		if profile.BitrateKbps > 0 {
			e.cfg.BitrateKbps = profile.BitrateKbps
		}
		if e.profileCRF != profile.CRF || e.vbvBufMultiplier != profile.VBVBufMultiplier || e.chromaPref != wantPref {
			e.profileCRF = profile.CRF
			e.vbvBufMultiplier = profile.VBVBufMultiplier
			e.policyDirty = true
		}
		e.chromaPref = wantPref
		return wantPref == ChromaPref420 && !e.hwProbed && !e.hwFailed &&
			e.cfg.Codec == CodecH264 && e.cfg.HWAccel == HWAccelAuto
	})
}

func (e *FFmpegEncoder) updatePolicyAndProbe(mutate func() bool) {
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return
	}
	if !mutate() {
		e.applySelectionLocked()
		e.mu.Unlock()
		return
	}
	e.mu.Unlock()

	e.ensureHWProbed()

	e.mu.Lock()
	if !e.closed {
		e.applySelectionLocked()
	}
	e.mu.Unlock()
}

func (e *FFmpegEncoder) ensureHWProbed() {
	e.probeMu.Lock()
	defer e.probeMu.Unlock()

	e.mu.Lock()
	if e.hwProbed || e.closed {
		e.mu.Unlock()
		return
	}
	bin, codec, ctx := e.bin, e.cfg.Codec, e.closeCtx
	e.mu.Unlock()

	probe := ProbeHardwareEncoder(ctx, HWProbeOptions{
		FFmpegBin: bin,
		Codec:     codec,
	})

	e.mu.Lock()
	if !e.hwProbed {
		e.hwProbe = probe
		e.hwProbed = true
	}
	e.mu.Unlock()
}

func (e *FFmpegEncoder) applySelectionLocked() {
	sel := SelectEncoder(EncoderSelectionInput{
		Codec:            e.cfg.Codec,
		Quality:          e.cfg.Quality,
		ChromaPreference: e.chromaPref,
		HWAccel:          e.cfg.HWAccel,
		HWProbe:          e.hwProbe,
		HWFailed:         e.hwFailed,
		SWFailed:         e.swFailed,
	})
	if sel.Encoder == e.videoEncoder && sel.VAAPIDevice == e.vaapiDevice && sel.UsingHW == e.usingHW {
		return
	}
	e.videoEncoder = sel.Encoder
	e.vaapiDevice = sel.VAAPIDevice
	e.usingHW = sel.UsingHW
	e.policyDirty = true
}

func (e *FFmpegEncoder) fallbackAfterEncodeErrorLocked(frame *Frame, origErr error) ([]byte, error) {
	if e.usingHW {
		e.hwFailed = true
		e.applySelectionLocked()
		return e.restartForFrameLocked(frame)
	}
	if !e.canFallbackSoftwareToHWLocked() {
		return nil, origErr
	}
	e.swFailed = true
	if !e.hwProbed {
		ctx := cmp.Or[context.Context](e.closeCtx, context.Background())
		e.hwProbe = ProbeHardwareEncoder(ctx, HWProbeOptions{
			FFmpegBin: e.bin,
			Codec:     e.cfg.Codec,
		})
		e.hwProbed = true
	}
	e.applySelectionLocked()
	if !e.usingHW {
		return nil, origErr
	}
	return e.restartForFrameLocked(frame)
}

func (e *FFmpegEncoder) canFallbackSoftwareToHWLocked() bool {
	return e.cfg.Codec == CodecH264 && e.cfg.HWAccel == HWAccelAuto && !e.hwFailed && !e.swFailed
}

func (e *FFmpegEncoder) restartForFrameLocked(frame *Frame) ([]byte, error) {
	w, h := e.targetDimsLocked(frame.Width, frame.Height)
	if err := e.startLocked(w, h); err != nil {
		return nil, err
	}
	e.forceKeyFrame = false
	e.policyDirty = false
	return packEvenRGBA(frame, w, h)
}
