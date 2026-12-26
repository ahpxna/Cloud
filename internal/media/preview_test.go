package media

import (
	"bytes"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"image/png"
	"testing"

	"github.com/gen2brain/h265/heic"
)

// Every format the server renders must come out upright, within the size
// limit, and with the original's colour profile.
func TestPreviewOfEachPhotoFormat(t *testing.T) {
	profile := make([]byte, 200)
	copy(profile[16:], "RGB ")
	copy(profile[36:], "acsp")
	red, blue := color.RGBA{R: 220, A: 255}, color.RGBA{B: 220, A: 255}
	photo := image.NewRGBA(image.Rect(0, 0, 300, 200)) // left red, right blue
	draw.Draw(photo, image.Rect(0, 0, 150, 200), image.NewUniform(red), image.Point{}, draw.Src)
	draw.Draw(photo, image.Rect(150, 0, 300, 200), image.NewUniform(blue), image.Point{}, draw.Src)

	var asJPEG, asPNG, asHEIC bytes.Buffer
	if err := (Preview{Image: photo, Profile: profile}).WriteJPEG(&asJPEG, 95); err != nil {
		t.Fatal(err)
	}
	if err := png.Encode(&asPNG, photo); err != nil {
		t.Fatal(err)
	}
	if err := heic.Encode(&asHEIC, photo, heic.EncodeOptions{Quality: 90, ICC: profile}); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name          string
		body          []byte
		orientation   int
		width, height int
		profile       []byte
		redAt, blueAt image.Point
	}{
		{"JPEG", asJPEG.Bytes(), 1, 150, 100, profile, image.Pt(20, 50), image.Pt(130, 50)},
		{"rotated JPEG", asJPEG.Bytes(), 6, 100, 150, profile, image.Pt(50, 20), image.Pt(50, 130)},
		{"PNG", asPNG.Bytes(), 1, 150, 100, nil, image.Pt(20, 50), image.Pt(130, 50)},
		{"HEIC ignores the EXIF orientation", asHEIC.Bytes(), 6, 150, 100, profile, image.Pt(20, 50), image.Pt(130, 50)},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			preview, err := NewPreview(bytes.NewReader(test.body), 150*100, test.orientation)
			if err != nil {
				t.Fatal(err)
			}
			var written bytes.Buffer
			if err := preview.WriteJPEG(&written, 90); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(jpegProfile(bytes.NewReader(written.Bytes())), test.profile) {
				t.Error("the colour profile was not carried over")
			}
			decoded, err := jpeg.Decode(&written)
			if err != nil {
				t.Fatal(err)
			}
			if size := decoded.Bounds().Size(); size != image.Pt(test.width, test.height) {
				t.Fatalf("size = %v", size)
			}
			near := func(at image.Point, want color.RGBA) {
				got := color.RGBAModel.Convert(decoded.At(at.X, at.Y)).(color.RGBA)
				for _, channel := range [][2]uint8{{got.R, want.R}, {got.G, want.G}, {got.B, want.B}} {
					if difference := int(channel[0]) - int(channel[1]); difference < -12 || difference > 12 {
						t.Fatalf("pixel %v = %v, want about %v", at, got, want)
					}
				}
			}
			near(test.redAt, red)
			near(test.blueAt, blue)
			if side := preview.Shrink(30).Image.Bounds().Size(); max(side.X, side.Y) != 30 {
				t.Errorf("thumbnail size = %v", side)
			}
		})
	}
	if _, err := NewPreview(bytes.NewReader(asHEIC.Bytes()[:asHEIC.Len()/2]), 150*100, 1); err == nil {
		t.Error("a truncated HEIC was rendered")
	}
	if _, err := NewPreview(bytes.NewReader([]byte("\x00\x00\x00\x18ftypqt  ")), 150*100, 1); err != ErrNotDecodable {
		t.Errorf("video error = %v", err)
	}
}
