package decoder

import (
	"context"
	"errors"
	"image"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xo/iv/ivctx"
)

func TestProduce(t *testing.T) {
	frames := Produce(func(ctx context.Context, s *Sink) error {
		for i := range 4 {
			if !s.Send(ctx, image.NewRGBA(image.Rect(0, 0, 1+i, 1)), time.Duration(i)*time.Second) {
				return errors.New("send refused")
			}
		}
		return nil
	})
	var widths []int
	var delays []time.Duration
	for frame, err := range frames(animCtx(t, ivctx.ModeNone)) {
		if err != nil {
			t.Fatalf("expected no error, got: %v", err)
		}
		widths = append(widths, frame.Image.Bounds().Dx())
		delays = append(delays, frame.Delay)
	}
	switch {
	case len(widths) != 4:
		t.Fatalf("expected 4 frames, got %d", len(widths))
	case widths[0] != 1 || widths[3] != 4:
		t.Errorf("expected the frames in order, got %v", widths)
	case delays[3] != 3*time.Second:
		t.Errorf("expected the delay to be carried with the frame, got %v", delays[3])
	}
}

// TestProduceStops checks that a playback that gives up part way through takes
// the producer with it, rather than leaving it making frames for a screen that
// has moved on.
func TestProduceStops(t *testing.T) {
	stopped := make(chan struct{})
	frames := Produce(func(ctx context.Context, s *Sink) error {
		defer close(stopped)
		for {
			if !s.Send(ctx, image.NewRGBA(image.Rect(0, 0, 1, 1)), 0) {
				return ctx.Err()
			}
		}
	})
	var n int
	for range frames(animCtx(t, ivctx.ModeNone)) {
		if n++; n == 3 {
			break
		}
	}
	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("expected the producer to stop with the playback")
	}
	if n != 3 {
		t.Errorf("expected 3 frames, got %d", n)
	}
}

// TestProduceError checks that a producer's error reaches the playback after
// the frames it managed to send.
func TestProduceError(t *testing.T) {
	errExpected := errors.New("expected")
	frames := Produce(func(ctx context.Context, s *Sink) error {
		s.Send(ctx, image.NewRGBA(image.Rect(0, 0, 1, 1)), 0)
		return errExpected
	})
	var n int
	var err error
	for _, v := range frames(animCtx(t, ivctx.ModeNone)) {
		if err = v; err != nil {
			break
		}
		n++
	}
	switch {
	case n != 1:
		t.Errorf("expected 1 frame ahead of the error, got %d", n)
	case !errors.Is(err, errExpected):
		t.Errorf("expected the producer's error, got: %v", err)
	}
}

// TestSinkScales checks that a frame is scaled to the display size as it is
// produced, that being work the playback would otherwise be doing between one
// frame and the next.
func TestSinkScales(t *testing.T) {
	frames := Produce(func(ctx context.Context, s *Sink) error {
		s.Send(ctx, image.NewRGBA(image.Rect(0, 0, 400, 200)), 0)
		return nil
	})
	ctx := animCtx(t, ivctx.ModeBestFit)
	ivctx.Get(ctx).Width, ivctx.Get(ctx).Height = 100, 100
	for frame := range frames(ctx) {
		if b := frame.Image.Bounds(); b.Dx() != 100 || b.Dy() != 50 {
			t.Errorf("expected the frame scaled to 100x50, got %s", b)
		}
	}
}

// TestProduceClosesFrames checks that Produce closes every frame image that
// was handed to Sink.Send: on normal completion, on early stop (including
// frames still buffered in the lookahead channel), and when ivimg.Prepare
// replaces the original image with a scaled copy.
func TestProduceClosesFrames(t *testing.T) {
	var created, closed atomic.Int64
	frames := Produce(func(ctx context.Context, s *Sink) error {
		for range 4 {
			created.Add(1)
			img := &closerImage{
				Image:   image.NewRGBA(image.Rect(0, 0, 1, 1)),
				onClose: func() { closed.Add(1) },
			}
			if !s.Send(ctx, img, 0) {
				return nil
			}
		}
		return nil
	})
	for range frames(animCtx(t, ivctx.ModeNone)) {
	}
	if got := closed.Load(); got != 4 {
		t.Errorf("expected 4 closed frames, got %d", got)
	}

	// Early stop must close both yielded frames and buffered lookahead frames.
	created.Store(0)
	closed.Store(0)
	var seen int
	for range frames(animCtx(t, ivctx.ModeNone)) {
		if seen++; seen == 2 {
			break
		}
	}
	if got, want := closed.Load(), created.Load(); got != want || want < 2 {
		t.Errorf("expected all %d created frames closed on early stop, got %d", want, got)
	}

	// When ivimg.Prepare scales a frame and returns a new image, Sink.Send
	// must close the original image right away.
	closed.Store(0)
	scaled := Produce(func(ctx context.Context, s *Sink) error {
		img := &closerImage{
			Image:   image.NewRGBA(image.Rect(0, 0, 400, 200)),
			onClose: func() { closed.Add(1) },
		}
		s.Send(ctx, img, 0)
		return nil
	})
	ctx := animCtx(t, ivctx.ModeBestFit)
	ivctx.Get(ctx).Width, ivctx.Get(ctx).Height = 100, 100
	for frame := range scaled(ctx) {
		if b := frame.Image.Bounds(); b.Dx() != 100 || b.Dy() != 50 {
			t.Errorf("expected frame scaled to 100x50, got %s", b)
		}
		if closed.Load() != 1 {
			t.Errorf("expected original frame closed once replaced by Prepare, got %d", closed.Load())
		}
	}
}

type closerImage struct {
	image.Image

	onClose func()
}

func (c *closerImage) Close() error {
	c.onClose()
	return nil
}

// animCtx returns a context configured the way the pipeline configures one for
// playback.
func animCtx(t *testing.T, mode ivctx.Mode) context.Context {
	t.Helper()
	c := ivctx.New()
	c.Mode, c.Animate = &mode, true
	return ivctx.WithConfig(t.Context(), c)
}
