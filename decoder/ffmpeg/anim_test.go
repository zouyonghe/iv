package ffmpeg

import (
	"bytes"
	"errors"
	"image"
	"image/color"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kenshaw/rasterm"
	"github.com/xo/iv/decoder"
	"github.com/xo/iv/ivctx"
	"github.com/xo/iv/ivimg"
)

// TestFrameCount checks that a video plays as many frames as fill its own
// length at the frame delay, however long it is (D43).
func TestFrameCount(t *testing.T) {
	const delay = time.Second / 24
	for _, test := range []struct {
		name  string
		dur   time.Duration
		delay time.Duration
		exp   int
	}{
		{"unknown", 0, delay, 0},
		{"negative", -time.Second, delay, 0},
		{"no rate", time.Minute, 0, 0},
		{"shorter than a frame", time.Millisecond, delay, 1},
		{"one second", time.Second, delay, 24},
		{"an hour", time.Hour, delay, 24 * 3600},
		// --fps takes as many frames as the rate it forces asks for
		{"forced to one a second", 10 * time.Second, time.Second, 10},
	} {
		t.Run(test.name, func(t *testing.T) {
			if n := frameCount(test.dur, test.delay); n != test.exp {
				t.Errorf("expected %d frames for %v at %v a frame, got %d", test.exp, test.dur, test.delay, n)
			}
		})
	}
}

// TestFrameDelay checks that a video plays at its own frame rate, up to
// [maxFPS], and at [maxFPS] when its rate is not known.
func TestFrameDelay(t *testing.T) {
	for _, test := range []struct {
		rate float64
		exp  time.Duration
	}{
		{24, time.Second / 24},
		{30, time.Second / 30},
		{60, time.Second / maxFPS},
		{0, time.Second / maxFPS},
	} {
		if d := frameDelay(test.rate); d != test.exp {
			t.Errorf("expected %v for %g fps, got %v", test.exp, test.rate, d)
		}
	}
}

// TestReadFrame checks that a frame is read as raw 24-bit RGB pixels, satisfies
// rasterm.RGBImage and ivimg.Opaque, returns its buffer to the pool on Close,
// and reports io.EOF when the stream ends inside a frame.
func TestReadFrame(t *testing.T) {
	buf := make([]byte, 2*2*3*2)
	for i := range buf {
		buf[i] = byte(i + 1)
	}
	free := make(chan []byte, 1)
	r := bytes.NewReader(buf[:len(buf)-1])
	img, err := readFrame(r, nil, 2, 2, free)
	switch {
	case err != nil:
		t.Fatalf("expected no error, got: %v", err)
	case !bytes.Equal(img.RGB(), buf[:12]) || img.Bounds().Dx() != 2 || img.Bounds().Dy() != 2:
		t.Errorf("expected the first 12 bytes as a 2x2 image, got %v %v", img.Bounds(), img.RGB())
	case !ivimg.Opaque(img):
		t.Error("expected rgb24 frame to report opaque")
	}
	if _, ok := ivimg.Raw(rasterm.Kitty, img).(rasterm.RGBImage); !ok {
		t.Errorf("expected rgb24 frame to pass through ivimg.Raw as rasterm.RGBImage, got %T", ivimg.Raw(rasterm.Kitty, img))
	}
	if got := img.At(1, 0); got != (color.RGBA{R: 4, G: 5, B: 6, A: 0xff}) {
		t.Errorf("expected pixel (1,0) = {4 5 6 255}, got %v", got)
	}
	if got := img.RGBA64At(1, 0); got != (color.RGBA64{R: 0x0404, G: 0x0505, B: 0x0606, A: 0xffff}) {
		t.Errorf("expected pixel64 (1,0) = {0x0404 0x0505 0x0606 0xffff}, got %v", got)
	}
	if got := img.At(-1, 0); got != (color.RGBA{}) {
		t.Errorf("expected zero color out of bounds, got %v", got)
	}
	if err := img.Close(); err != nil {
		t.Fatalf("expected no close error, got: %v", err)
	}
	// Closing twice must not put the same buffer back twice, and reading a
	// closed frame must return zero colors rather than panic.
	if err := img.Close(); err != nil {
		t.Fatalf("expected no second close error, got: %v", err)
	}
	if got := img.At(1, 0); got != (color.RGBA{}) {
		t.Errorf("expected zero color after Close, got %v", got)
	}
	if got := img.RGBA64At(1, 0); got != (color.RGBA64{}) {
		t.Errorf("expected zero color64 after Close, got %v", got)
	}
	select {
	case recycled := <-free:
		if len(recycled) != 12 {
			t.Errorf("expected 12-byte recycled buffer, got %d", len(recycled))
		}
	default:
		t.Error("expected Close to return the buffer to the free channel")
	}
	if _, err := readFrame(r, nil, 2, 2, free); !errors.Is(err, io.EOF) {
		t.Errorf("expected %v, got: %v", io.EOF, err)
	}
}

// BenchmarkReadFrame measures steady-state 1080p frame reads with buffer reuse.
func BenchmarkReadFrame(b *testing.B) {
	const w, h = 1920, 1080
	raw := make([]byte, w*h*3)
	free := make(chan []byte, 2)
	free <- make([]byte, len(raw))
	r := bytes.NewReader(raw)
	b.SetBytes(int64(len(raw)))
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		r.Reset(raw)
		pix := <-free
		img, err := readFrame(r, pix, w, h, free)
		if err != nil {
			b.Fatal(err)
		}
		if err := img.Close(); err != nil {
			b.Fatal(err)
		}
	}
}

// TestProbeParsing checks that the video's length, size, frame rate and
// rotation are read out of ffprobe's output, and that a stream carrying no
// length of its own does not hide the one the container recorded. ffprobe
// ends each line with a carriage return and a line feed on Windows, and with
// a line feed elsewhere.
func TestProbeParsing(t *testing.T) {
	const out = `[STREAM]
width=1920
height=1080
r_frame_rate=30/1
avg_frame_rate=24000/1001
duration=N/A
rotation=-90
[/STREAM]
[FORMAT]
duration=95.500000
[/FORMAT]
`
	for _, eol := range []string{"\n", "\r\n"} {
		t.Run(strconv.Quote(eol), func(t *testing.T) {
			buf := []byte(strings.ReplaceAll(out, "\n", eol))
			if d := duration(buf); d != 95500*time.Millisecond {
				t.Errorf("expected 95.5s, got %v", d)
			}
			if w, h := number(widthRE, buf), number(heightRE, buf); w != 1920 || h != 1080 {
				t.Errorf("expected 1920x1080, got %dx%d", w, h)
			}
			if rate := frameRate(buf); rate != 24000.0/1001 {
				t.Errorf("expected %g fps, got %g", 24000.0/1001, rate)
			}
			if r := rotation(buf); r != 270 {
				t.Errorf("expected a rotation of 270, got %d", r)
			}
			if d := duration([]byte("duration=N/A" + eol)); d != 0 {
				t.Errorf("expected no duration, got %v", d)
			}
		})
	}
}

// TestFrameRateParsing checks that the average frame rate is read as the
// fraction that ffprobe writes, and that the base rate is read when the
// average is not known.
func TestFrameRateParsing(t *testing.T) {
	for _, test := range []struct {
		out string
		exp float64
	}{
		{"r_frame_rate=30/1\navg_frame_rate=24000/1001\n", 24000.0 / 1001},
		{"r_frame_rate=25/1\navg_frame_rate=0/0\n", 25},
		{"r_frame_rate=0/0\navg_frame_rate=0/0\n", 0},
		{"", 0},
	} {
		if rate := frameRate([]byte(test.out)); rate != test.exp {
			t.Errorf("expected %g for %q, got %g", test.exp, test.out, rate)
		}
	}
}

// TestRotationParsing checks that a rotation is read in degrees from 0 to
// 359, as ffprobe writes it for a video that a phone recorded.
func TestRotationParsing(t *testing.T) {
	for _, test := range []struct {
		out string
		exp int
	}{
		{"rotation=90\n", 90},
		{"rotation=-90\n", 270},
		{"rotation=-90.000000\n", 270},
		{"rotation=180\n", 180},
		{"width=640\n", 0},
	} {
		if r := rotation([]byte(test.out)); r != test.exp {
			t.Errorf("expected %d for %q, got %d", test.exp, test.out, r)
		}
	}
}

// TestAnimate checks that a video plays every frame at its own frame rate and
// size, for its whole length (D43). testsrc2.mp4 is 10 s at 24 frames a
// second and 640x360.
func TestAnimate(t *testing.T) {
	anim := testAnimate(t, filepath.Join("..", "..", "testdata", "ffmpeg", "testsrc2.mp4"))
	switch {
	case !anim.Video:
		t.Error("expected a video")
	case anim.Count != 240:
		t.Errorf("expected 240 frames, got %d", anim.Count)
	case anim.Duration != 10*time.Second:
		t.Errorf("expected 10s, got %v", anim.Duration)
	}
	var n int
	for frame, err := range anim.Frames(t.Context()) {
		if err != nil {
			t.Fatalf("expected no error, got: %v", err)
		}
		if size := frame.Image.Bounds().Size(); size != image.Pt(640, 360) {
			t.Fatalf("expected 640x360, got %v", size)
		}
		if frame.Delay != time.Second/24 {
			t.Fatalf("expected %v a frame, got %v", time.Second/24, frame.Delay)
		}
		if _, ok := frame.Image.(rasterm.RGBImage); !ok {
			t.Fatalf("expected packed RGB for opaque H.264, got %T", frame.Image)
		}
		n++
	}
	if n != anim.Count {
		t.Errorf("expected %d frames, got %d", anim.Count, n)
	}
}

func TestAnimateAlpha(t *testing.T) {
	pathName := filepath.Join(t.TempDir(), "alpha.mov")
	_, err := ffmpeg.CombinedOutput(t.Context(), "-loglevel", "error", "-f", "lavfi",
		"-i", "color=c=red@0.25:s=32x16:r=2:d=1,format=argb",
		"-f", "lavfi", "-i", "color=c=blue:s=64x32:r=2:d=1",
		"-map", "0:v", "-map", "1:v", "-c:v:0", "qtrle", "-c:v:1", "mpeg4",
		"-disposition:v:0", "0", "-disposition:v:1", "default", pathName)
	if err != nil {
		t.Fatal(err)
	}
	anim := testAnimate(t, pathName)
	var n int
	for frame, err := range anim.Frames(t.Context()) {
		if err != nil {
			t.Fatal(err)
		}
		if _, _, _, a := frame.Image.At(0, 0).RGBA(); a != 0x3f3f && a != 0x4040 {
			t.Errorf("expected 25%% opacity from the first stream, got alpha %#x", a)
		}
		n++
	}
	if n != 2 {
		t.Errorf("expected 2 frames, got %d", n)
	}
}

// TestAnimateRotated checks that a video that is stored rotated by 90
// degrees, as a phone records one, plays upright. ffmpeg turns the frames
// upright, so each frame is 360x640.
func TestAnimateRotated(t *testing.T) {
	anim := testAnimate(t, filepath.Join("..", "..", "testdata", "ffmpeg", "testsrc2-rotated.mp4"))
	for frame, err := range anim.Frames(t.Context()) {
		if err != nil {
			t.Fatalf("expected no error, got: %v", err)
		}
		if size := frame.Image.Bounds().Size(); size != image.Pt(360, 640) {
			t.Errorf("expected 360x640, got %v", size)
		}
		break
	}
}

// testAnimate returns the animation of the video at pathName, with a display
// large enough that no frame is scaled. It closes the animation at the end of
// the test.
func testAnimate(t *testing.T, pathName string) *decoder.Anim {
	t.Helper()
	c := ivctx.New()
	c.Animate, c.Width, c.Height = true, 4096, 4096
	ctx := ivctx.WithPathName(ivctx.WithConfig(t.Context(), c), pathName)
	f, err := os.Open(pathName)
	if err != nil {
		t.Fatalf("expected no error, got: %v", err)
	}
	defer f.Close()
	res, err := animate(ctx, f)
	if err != nil {
		t.Fatalf("expected no error, got: %v", err)
	}
	anim, ok := res.(*decoder.Anim)
	if !ok {
		t.Fatalf("expected *decoder.Anim, got %T", res)
	}
	t.Cleanup(func() {
		if err := anim.Close(); err != nil {
			t.Errorf("expected no error, got: %v", err)
		}
	})
	return anim
}
