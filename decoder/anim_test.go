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

func TestProduceReturnsBeforeProducerExits(t *testing.T) {
	cleanup := make(chan struct{})
	defer close(cleanup)
	frames := Produce(func(ctx context.Context, s *Sink) error {
		s.Send(ctx, image.NewRGBA(image.Rect(0, 0, 1, 1)), 0)
		<-ctx.Done()
		<-cleanup
		return nil
	})
	ctx := animCtx(t, ivctx.ModeNone)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		for range frames(ctx) {
			break
		}
	}()
	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("playback waited for the producer after an early stop")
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

func TestProduceClosesOwnedFrames(t *testing.T) {
	for _, test := range []struct {
		name  string
		early bool
	}{{"complete", false}, {"early stop", true}} {
		t.Run(test.name, func(t *testing.T) {
			const total = 4
			closed := make(chan int, 2*total)
			queued := make(chan struct{})
			frames := Produce(func(ctx context.Context, s *Sink) error {
				defer close(queued)
				for i := range total {
					img := &closerImage{
						Image:   image.NewRGBA(image.Rect(0, 0, 400, 200)),
						onClose: func() { closed <- i },
					}
					if !s.SendOwned(ctx, img, 0) {
						return errors.New("send refused")
					}
				}
				return nil
			})
			ctx := animCtx(t, ivctx.ModeBestFit)
			ivctx.Get(ctx).Width, ivctx.Get(ctx).Height = 100, 100
			for frame, err := range frames(ctx) {
				if err != nil {
					t.Fatal(err)
				}
				if size := frame.Image.Bounds().Size(); size != image.Pt(100, 50) {
					t.Errorf("expected a 100x50 frame, got %v", size)
				}
				if test.early {
					<-queued
					if len(closed) != 0 {
						t.Error("closed an owned frame before playback used or discarded it")
					}
					break
				}
			}
			var seen [total]bool
			timeout := time.After(10 * time.Second)
			for range total {
				select {
				case i := <-closed:
					if seen[i] {
						t.Errorf("closed frame %d twice", i)
					}
					seen[i] = true
				case <-timeout:
					t.Fatal("an owned frame did not close")
				}
			}
		})
	}
}

func TestProduceBorrowsFrames(t *testing.T) {
	var closed atomic.Int64
	img := &closerImage{
		Image:   image.NewRGBA(image.Rect(0, 0, 1, 1)),
		onClose: func() { closed.Add(1) },
	}
	frames := Produce(func(ctx context.Context, s *Sink) error {
		s.Send(ctx, img, 0)
		return nil
	})
	for range 2 {
		for range frames(animCtx(t, ivctx.ModeNone)) {
		}
	}
	if got := closed.Load(); got != 0 {
		t.Errorf("closed the borrowed frame %d times", got)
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
