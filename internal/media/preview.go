package media

import (
	"bufio"
	"bytes"
	"compress/zlib"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/draw"
	"image/jpeg"
	_ "image/png" // register the decoder for NewPreview
	"io"
	"math"

	"github.com/gen2brain/h265/heic"
)

const (
	// maxPreviewSourcePixels bounds what NewPreview will decode (memory use is
	// roughly 1.5-4 bytes per pixel).
	maxPreviewSourcePixels = 100_000_000
	// maxHEICSourcePixels is lower because HEIC decodes to 4 bytes per pixel
	// on top of its own planes. It still covers 48 MP iPhone photos.
	maxHEICSourcePixels = 50_000_000
	// maxProfileBytes keeps an embedded colour profile inside one JPEG segment
	// and small next to the preview itself. iPhone profiles are about 500 bytes.
	maxProfileBytes = 16 << 10
)

// ErrNotDecodable means the server cannot render this format (video, HDR HEIC
// and others); the owner's browser renders those previews instead.
var ErrNotDecodable = errors.New("format cannot be decoded on the server")

// Preview is a decoded photo, scaled and turned upright.
type Preview struct {
	Image *image.RGBA
	// Profile is the photo's RGB colour profile. Empty means sRGB.
	Profile []byte
}

// NewPreview decodes a JPEG, PNG or HEIC photo and scales it to at most
// maxPixels. The EXIF orientation applies to JPEG and PNG; HEIC files carry
// their own rotation.
func NewPreview(r io.ReadSeeker, maxPixels, orientation int) (preview Preview, err error) {
	// A decoder bug on a damaged file must cost one preview, not the gateway.
	defer func() {
		if failure := recover(); failure != nil {
			preview, err = Preview{}, fmt.Errorf("decode photo: %v", failure)
		}
	}()
	config, format, err := image.DecodeConfig(r)
	if err != nil {
		return Preview{}, ErrNotDecodable
	}
	limit := maxPreviewSourcePixels
	if format == "heic" {
		limit = maxHEICSourcePixels
	}
	if config.Width <= 0 || config.Height <= 0 || config.Width > limit/config.Height {
		return Preview{}, ErrNotDecodable
	}
	if _, err := r.Seek(0, io.SeekStart); err != nil {
		return Preview{}, err
	}
	var source image.Image
	var profile []byte
	switch format {
	case "heic":
		orientation = 1
		source, profile, err = decodeHEIC(r)
	case "jpeg", "png":
		if source, _, err = image.Decode(r); err != nil {
			break
		}
		if _, err = r.Seek(0, io.SeekStart); err != nil {
			break
		}
		if format == "jpeg" {
			profile = jpegProfile(r)
		} else {
			profile = pngProfile(r)
		}
	default:
		return Preview{}, ErrNotDecodable
	}
	if err != nil {
		return Preview{}, err
	}
	bounds := source.Bounds()
	scale := min(1, math.Sqrt(float64(maxPixels)/float64(bounds.Dx()*bounds.Dy())))
	return Preview{Image: orient(resize(source, scale), orientation), Profile: rgbProfile(profile)}, nil
}

// Shrink returns a copy whose longer side is at most maxSide.
func (p Preview) Shrink(maxSide int) Preview {
	bounds := p.Image.Bounds()
	scale := min(1, float64(maxSide)/float64(max(bounds.Dx(), bounds.Dy())))
	return Preview{Image: resize(p.Image, scale), Profile: p.Profile}
}

// WriteJPEG encodes the preview with its colour profile and no other metadata.
func (p Preview) WriteJPEG(w io.Writer, quality int) error {
	var encoded bytes.Buffer
	if err := jpeg.Encode(&encoded, p.Image, &jpeg.Options{Quality: quality}); err != nil {
		return err
	}
	body := encoded.Bytes()
	if len(p.Profile) > 0 {
		// The profile goes in an APP2 segment right after the start marker.
		segment := append([]byte{0xFF, 0xD8, 0xFF, 0xE2, 0, 0}, jpegProfileHeader...)
		segment = append(append(segment, 1, 1), p.Profile...)
		binary.BigEndian.PutUint16(segment[4:], uint16(len(segment)-4))
		if _, err := w.Write(segment); err != nil {
			return err
		}
		body = body[2:]
	}
	_, err := w.Write(body)
	return err
}

func decodeHEIC(r io.Reader) (image.Image, []byte, error) {
	// One thread keeps the decoder on the goroutine that recovers its panics.
	source, info, err := heic.DecodeColor(r, heic.Options{AutoRotate: true, Threads: 1, FrameSizeLimit: maxHEICSourcePixels})
	if err != nil {
		return nil, nil, err
	}
	const perceptualQuantizer, hybridLogGamma = 16, 18
	if info.Transfer == perceptualQuantizer || info.Transfer == hybridLogGamma {
		return nil, nil, ErrNotDecodable // needs tone mapping
	}
	return source, bytes.Clone(info.ICCP), nil
}

var jpegProfileHeader = []byte("ICC_PROFILE\x00")

// jpegProfile finds a colour profile stored in a single APP2 segment.
func jpegProfile(r io.Reader) []byte {
	reader := bufio.NewReader(r)
	var marker [2]byte
	if _, err := io.ReadFull(reader, marker[:]); err != nil {
		return nil
	}
	for {
		var header [4]byte
		if _, err := io.ReadFull(reader, header[:]); err != nil || header[0] != 0xFF {
			return nil
		}
		length := int(binary.BigEndian.Uint16(header[2:])) - 2
		if length < 0 || header[1] == 0xDA { // start of the pixels
			return nil
		}
		if header[1] != 0xE2 || length > len(jpegProfileHeader)+2+maxProfileBytes {
			if _, err := reader.Discard(length); err != nil {
				return nil
			}
			continue
		}
		segment := make([]byte, length)
		if _, err := io.ReadFull(reader, segment); err != nil {
			return nil
		}
		body, found := bytes.CutPrefix(segment, jpegProfileHeader)
		if found && len(body) > 2 && body[1] == 1 {
			return body[2:]
		}
	}
}

// pngProfile reads the iCCP chunk, which precedes the pixels.
func pngProfile(r io.Reader) []byte {
	reader := bufio.NewReader(r)
	if _, err := reader.Discard(8); err != nil {
		return nil
	}
	for {
		var header [8]byte
		if _, err := io.ReadFull(reader, header[:]); err != nil {
			return nil
		}
		length, kind := binary.BigEndian.Uint32(header[:]), string(header[4:])
		if kind == "IDAT" || length > math.MaxInt32-4 {
			return nil
		}
		if kind != "iCCP" || length > maxProfileBytes {
			if _, err := reader.Discard(int(length) + 4); err != nil {
				return nil
			}
			continue
		}
		chunk := make([]byte, length)
		if _, err := io.ReadFull(reader, chunk); err != nil {
			return nil
		}
		_, body, found := bytes.Cut(chunk, []byte{0})
		if !found || len(body) < 1 || body[0] != 0 {
			return nil
		}
		inflated, err := zlib.NewReader(bytes.NewReader(body[1:]))
		if err != nil {
			return nil
		}
		profile, err := io.ReadAll(io.LimitReader(inflated, maxProfileBytes+1))
		if err != nil {
			return nil
		}
		return profile
	}
}

// rgbProfile drops profiles that do not describe the RGB pixels of a Preview.
func rgbProfile(profile []byte) []byte {
	if len(profile) < 128 || len(profile) > maxProfileBytes ||
		string(profile[16:20]) != "RGB " || string(profile[36:40]) != "acsp" {
		return nil
	}
	return profile
}

// share says how one source pixel is divided over the target: first parts go
// to the target pixel, second parts to the one after it.
type share struct {
	target        int
	first, second uint32
}

func shares(source, target int) []share {
	result := make([]share, source)
	for i := range result {
		start, end := i*target, (i+1)*target
		pixel := start / source
		edge := min(end, (pixel+1)*source)
		result[i] = share{target: pixel, first: uint32(edge - start), second: uint32(end - edge)}
	}
	return result
}

// resize averages the source area under each target pixel, counting source
// pixels on an edge by the part that falls inside. scale is at most 1.
func resize(source image.Image, scale float64) *image.RGBA {
	bounds := source.Bounds()
	width, height := bounds.Dx(), bounds.Dy()
	targetWidth := max(1, int(float64(width)*scale+0.5))
	targetHeight := max(1, int(float64(height)*scale+0.5))
	target := image.NewRGBA(image.Rect(0, 0, targetWidth, targetHeight))
	if targetWidth == width && targetHeight == height {
		draw.Draw(target, target.Bounds(), source, bounds.Min, draw.Src)
		return target
	}
	columns, rows := shares(width, targetWidth), shares(height, targetHeight)
	pixels := image.NewRGBA(image.Rect(0, 0, width, 1))
	// One spare pixel takes the empty second part of the last column.
	line := make([]uint32, (targetWidth+1)*4)
	sums := make([]uint64, targetWidth*4)
	total := uint64(width) * uint64(height)
	for y, row := range rows {
		draw.Draw(pixels, pixels.Bounds(), source, image.Pt(bounds.Min.X, bounds.Min.Y+y), draw.Src)
		clear(line)
		for x, column := range columns {
			from, to := pixels.Pix[x*4:x*4+4], line[column.target*4:column.target*4+8]
			for c := range from {
				value := uint32(from[c])
				to[c] += value * column.first
				to[c+4] += value * column.second
			}
		}
		for i := range sums {
			sums[i] += uint64(line[i]) * uint64(row.first)
		}
		if y+1 < height && rows[y+1].target == row.target {
			continue
		}
		output := target.Pix[row.target*target.Stride:]
		for i := range sums {
			output[i] = uint8((sums[i] + total/2) / total)
			sums[i] = uint64(line[i]) * uint64(row.second)
		}
	}
	return target
}

// orient applies an EXIF orientation (1-8) so the image displays upright.
func orient(source *image.RGBA, orientation int) *image.RGBA {
	if orientation <= 1 || orientation > 8 {
		return source
	}
	bounds := source.Bounds()
	width, height := bounds.Dx(), bounds.Dy()
	targetWidth, targetHeight := width, height
	if orientation >= 5 {
		targetWidth, targetHeight = height, width
	}
	target := image.NewRGBA(image.Rect(0, 0, targetWidth, targetHeight))
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			var tx, ty int
			switch orientation {
			case 2:
				tx, ty = width-1-x, y
			case 3:
				tx, ty = width-1-x, height-1-y
			case 4:
				tx, ty = x, height-1-y
			case 5:
				tx, ty = y, x
			case 6:
				tx, ty = height-1-y, x
			case 7:
				tx, ty = height-1-y, width-1-x
			case 8:
				tx, ty = y, width-1-x
			}
			target.SetRGBA(tx, ty, source.RGBAAt(x, y))
		}
	}
	return target
}
