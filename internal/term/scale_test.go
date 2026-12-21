package term_test

import (
	"math"
	"testing"

	"github.com/lw396/termcast-browser/internal/protocol"
	"github.com/lw396/termcast-browser/internal/term"
)

type aspectFitCase struct {
	name         string
	in           term.AspectFitInput
	wantX, wantY int
	wantW, wantH int
	clickCanvasX float64
	clickCanvasY float64
	wantPageX    float64
	wantPageY    float64
	wantInside   bool
	outsideX     float64
	outsideY     float64
}

var aspectFitCases = []aspectFitCase{
	{
		name: "vertical letterbox top and bottom bars",
		in:   term.AspectFitInput{SrcW: 1200, SrcH: 600, CanvasW: 600, CanvasH: 500, PageW: 1200, PageH: 600},
		wantX: 0, wantY: 100, wantW: 600, wantH: 300,
		clickCanvasX: 450, clickCanvasY: 325, wantPageX: 900, wantPageY: 450, wantInside: true, outsideX: 300, outsideY: 40,
	},
	{
		name: "horizontal pillarbox left and right bars",
		in:   term.AspectFitInput{SrcW: 600, SrcH: 900, CanvasW: 1000, CanvasH: 450, PageW: 600, PageH: 900},
		wantX: 350, wantY: 0, wantW: 300, wantH: 450,
		clickCanvasX: 425, clickCanvasY: 300, wantPageX: 150, wantPageY: 600, wantInside: true, outsideX: 100, outsideY: 200,
	},
	{
		name: "exact aspect ratio match with upscale",
		in:   term.AspectFitInput{SrcW: 400, SrcH: 200, CanvasW: 800, CanvasH: 400, PageW: 400, PageH: 200},
		wantX: 0, wantY: 0, wantW: 800, wantH: 400,
		clickCanvasX: 600, clickCanvasY: 100, wantPageX: 300, wantPageY: 50, wantInside: true, outsideX: -1, outsideY: 10,
	},
	{
		name: "DPR 2 frame maps back to CSS viewport",
		in:   term.AspectFitInput{SrcW: 1600, SrcH: 800, CanvasW: 800, CanvasH: 600, PageW: 800, PageH: 400},
		wantX: 0, wantY: 100, wantW: 800, wantH: 400,
		clickCanvasX: 200, clickCanvasY: 300, wantPageX: 200, wantPageY: 200, wantInside: true, outsideX: 200, outsideY: 550,
	},
}

func TestComputeAspectFitAndInverseMapping(t *testing.T) {
	for _, tc := range aspectFitCases {
		t.Run(tc.name, func(t *testing.T) {
			tr := term.ComputeAspectFit(tc.in)
			if !tr.Active() {
				t.Fatalf("ComputeAspectFit(%+v) not active", tc.in)
			}
			if tr.ContentX != tc.wantX || tr.ContentY != tc.wantY || tr.ContentW != tc.wantW || tr.ContentH != tc.wantH {
				t.Fatalf("content rect = (%d,%d %dx%d), want (%d,%d %dx%d)",
					tr.ContentX, tr.ContentY, tr.ContentW, tr.ContentH, tc.wantX, tc.wantY, tc.wantW, tc.wantH)
			}
			pt := tr.CanvasToPage(tc.clickCanvasX, tc.clickCanvasY)
			if pt.Inside != tc.wantInside || math.Abs(pt.X-tc.wantPageX) > 0.01 || math.Abs(pt.Y-tc.wantPageY) > 0.01 {
				t.Fatalf("CanvasToPage = %+v, want (%.2f, %.2f, inside=%v)", pt, tc.wantPageX, tc.wantPageY, tc.wantInside)
			}
			if outPt := tr.CanvasToPage(tc.outsideX, tc.outsideY); outPt.Inside {
				t.Fatalf("CanvasToPage(outside %.1f,%.1f) = %+v, want Inside=false", tc.outsideX, tc.outsideY, outPt)
			}
		})
	}
}

func TestScaleAspectFitRGBALetterboxAndPillarboxPixels(t *testing.T) {
	src := makeQuadrantRGBA(4, 2)

	t.Run("vertical letterbox", func(t *testing.T) {
		tr := term.ComputeAspectFit(term.AspectFitInput{
			SrcW: 4, SrcH: 2, CanvasW: 4, CanvasH: 6, PageW: 4, PageH: 2,
		})
		dst := term.ScaleAspectFitRGBA(src, tr)
		if dst.Width != 4 || dst.Height != 6 || len(dst.Data) != 4*6*4 {
			t.Fatalf("scaled size = %dx%d len=%d, want 4x6 len=%d", dst.Width, dst.Height, len(dst.Data), 4*6*4)
		}
		assertRGBAEqual(t, rgbaExpect{got: pixelAt(dst, 1, 0), want: [4]byte{0, 0, 0, 255}, label: "top letterbox bar"})
		assertRGBAEqual(t, rgbaExpect{got: pixelAt(dst, 1, 5), want: [4]byte{0, 0, 0, 255}, label: "bottom letterbox bar"})
		assertRGBAEqual(t, rgbaExpect{got: pixelAt(dst, 0, 2), want: [4]byte{220, 20, 20, 255}, label: "left content red"})
		assertRGBAEqual(t, rgbaExpect{got: pixelAt(dst, 3, 3), want: [4]byte{20, 40, 220, 255}, label: "right content blue"})
	})

	t.Run("horizontal pillarbox", func(t *testing.T) {
		tr := term.ComputeAspectFit(term.AspectFitInput{
			SrcW: 4, SrcH: 2, CanvasW: 12, CanvasH: 2, PageW: 4, PageH: 2,
		})
		dst := term.ScaleAspectFitRGBA(src, tr)
		if dst.Width != 12 || dst.Height != 2 {
			t.Fatalf("scaled size = %dx%d, want 12x2", dst.Width, dst.Height)
		}
		assertRGBAEqual(t, rgbaExpect{got: pixelAt(dst, 0, 0), want: [4]byte{0, 0, 0, 255}, label: "left pillarbox bar"})
		assertRGBAEqual(t, rgbaExpect{got: pixelAt(dst, 11, 1), want: [4]byte{0, 0, 0, 255}, label: "right pillarbox bar"})
		assertRGBAEqual(t, rgbaExpect{got: pixelAt(dst, 4, 0), want: [4]byte{220, 20, 20, 255}, label: "content left red"})
		assertRGBAEqual(t, rgbaExpect{got: pixelAt(dst, 7, 1), want: [4]byte{20, 40, 220, 255}, label: "content right blue"})
	})
}

func TestInputParserAppliesCanvasTransformAndDropsLetterboxClicks(t *testing.T) {
	p := term.NewInputParser()
	p.SetWinSize(term.WinSize{Cols: 60, Rows: 20, WidthPx: 600, HeightPx: 400})
	p.SetTopBarRows(2)

	tr := term.ComputeAspectFit(term.AspectFitInput{
		SrcW: 1200, SrcH: 600,
		CanvasW: 600, CanvasH: 360,
		PageW: 1200, PageH: 600,
	})
	p.SetCanvasTransform(tr)

	events, err := p.FeedEvents([]byte("\x1b[<0;30;3M"))
	if err != nil {
		t.Fatalf("FeedEvents(letterbox click) error = %v", err)
	}
	if len(events) != 0 {
		t.Fatalf("expected letterbox MouseDown to be dropped, got %+v", events)
	}

	events, err = p.FeedEvents([]byte("\x1b[<0;47;6M\x1b[<0;47;6m"))
	if err != nil {
		t.Fatalf("FeedEvents(content click) error = %v", err)
	}
	if len(events) != 2 || events[0].Control == nil || events[0].Control.Mouse == nil {
		t.Fatalf("unexpected events = %+v", events)
	}
	down := events[0].Control.Mouse
	if down.Action != protocol.MouseDown || math.Abs(down.X-930) > 0.01 || math.Abs(down.Y-80) > 0.01 {
		t.Fatalf("mapped MouseDown = (%.2f, %.2f), want (930, 80)", down.X, down.Y)
	}
}

func TestScaleAspectFitRGBAToDoesNotCorruptAliasedSource(t *testing.T) {
	src := makeQuadrantRGBA(8, 4)
	tr := term.ComputeAspectFit(term.AspectFitInput{SrcW: 8, SrcH: 4, CanvasW: 4, CanvasH: 4})

	out := term.ScaleAspectFitRGBATo(src.Data, src, tr)
	if got := pixelAt(out, 0, 2); got[0] < 180 {
		t.Fatalf("scaled left pixel = %v, want red (aliased buffer corrupted src)", got)
	}
	if got := pixelAt(src, 0, 0); got != ([4]byte{220, 20, 20, 255}) {
		t.Fatalf("source pixel mutated to %v, want original red", got)
	}
}

func makeQuadrantRGBA(w, h int) term.RGBAImage {
	data := make([]byte, w*h*4)
	for y := range h {
		for x := range w {
			off := (y*w + x) * 4
			if x < w/2 {
				data[off], data[off+1], data[off+2], data[off+3] = 220, 20, 20, 255
			} else {
				data[off], data[off+1], data[off+2], data[off+3] = 20, 40, 220, 255
			}
		}
	}
	return term.RGBAImage{Width: w, Height: h, Data: data}
}

func pixelAt(img term.RGBAImage, x, y int) [4]byte {
	off := (y*img.Width + x) * 4
	return [4]byte{img.Data[off], img.Data[off+1], img.Data[off+2], img.Data[off+3]}
}

type rgbaExpect struct {
	got   [4]byte
	want  [4]byte
	label string
}

func assertRGBAEqual(t *testing.T, exp rgbaExpect) {
	t.Helper()
	if exp.got != exp.want {
		t.Fatalf("%s pixel = %v, want %v", exp.label, exp.got, exp.want)
	}
}
