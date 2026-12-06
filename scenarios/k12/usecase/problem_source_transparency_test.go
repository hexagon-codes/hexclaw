package usecase

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"testing"

	"github.com/hexagon-codes/hexclaw/scenarios/k12"
	k12storage "github.com/hexagon-codes/hexclaw/scenarios/k12/storage"
)

func TestProblemSourceTransparentPaperPreservesInkOnWhite(t *testing.T) {
	source := image.NewNRGBA(image.Rect(0, 0, 3, 1))
	source.SetNRGBA(0, 0, color.NRGBA{R: 255, G: 255, B: 255, A: 0})
	source.SetNRGBA(1, 0, color.NRGBA{A: 255})
	source.SetNRGBA(2, 0, color.NRGBA{A: 128})
	var b bytes.Buffer
	if err := png.Encode(&b, source); err != nil {
		t.Fatal(err)
	}
	raw := append([]byte(nil), b.Bytes()...)
	ready := ReadyPageAsset{Data: raw, Metadata: k12storage.PageAssetMetadata{OrientationPolicy: k12storage.PageAssetOrientationVerified, OrientationPolicyVersion: pageAssetOrientationPolicyVersion, PixelWidth: 3, PixelHeight: 1, TransformChainJSON: "[]"}}
	for _, region := range []*k12.SourcePixelRegion{nil, {X: 1, Y: 0, Width: 2, Height: 1}} {
		got, err := normalizeProblemSourceOCRImage(ready, region)
		if err != nil {
			t.Fatal(err)
		}
		pixels, _, err := image.Decode(bytes.NewReader(got.Data))
		if err != nil {
			t.Fatal(err)
		}
		offset := 0
		if region != nil {
			offset = region.X
		}
		for x := 0; x < pixels.Bounds().Dx(); x++ {
			c := color.NRGBAModel.Convert(pixels.At(x, 0)).(color.NRGBA)
			expected := []uint8{255, 0, 127}[x+offset]
			if c.A != 255 || c.R != expected || c.G != expected || c.B != expected {
				t.Fatalf("pixel %d: %+v want gray=%d opaque", x, c, expected)
			}
		}
	}
	if !bytes.Equal(raw, ready.Data) {
		t.Fatal("original asset modified")
	}
}
