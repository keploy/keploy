package fakeconn

import (
	"errors"
	"io"
	"testing"
	"time"
)

func TestPeekOrStop(t *testing.T) {
	t.Run("returns ErrStopped on empty open stream and stays usable", func(t *testing.T) {
		ch := make(chan Chunk, 2)
		fc := New(ch, nil, nil)
		stop := make(chan struct{})

		done := make(chan error, 1)
		go func() {
			_, err := fc.PeekOrStop(stop)
			done <- err
		}()

		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if waiting, _ := fc.Waiting(); waiting {
				break
			}
			time.Sleep(time.Millisecond)
		}
		close(stop)

		select {
		case err := <-done:
			if !errors.Is(err, ErrStopped) {
				t.Fatalf("PeekOrStop = %v, want ErrStopped", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("PeekOrStop did not unblock on stop")
		}

		// Stream remains open and usable for subsequent reads.
		ch <- Chunk{ConnSeq: 2, Bytes: []byte("HTTP/1.1 200 OK\r\n\r\n")}
		got, err := fc.Peek()
		if err != nil {
			t.Fatalf("Peek after ErrStopped = %v, want nil", err)
		}
		if string(got.Bytes) != "HTTP/1.1 200 OK\r\n\r\n" {
			t.Fatalf("Peek bytes = %q, want HTTP/1.1 200 OK", string(got.Bytes))
		}
	})

	t.Run("buffered chunk wins over closed stop channel", func(t *testing.T) {
		ch := make(chan Chunk, 1)
		ch <- Chunk{ConnSeq: 3, Bytes: []byte("answer")}
		fc := New(ch, nil, nil)
		stop := make(chan struct{})
		close(stop)

		got, err := fc.PeekOrStop(stop)
		if err != nil {
			t.Fatalf("PeekOrStop = %v, want buffered chunk", err)
		}
		if string(got.Bytes) != "answer" {
			t.Fatalf("got %q, want %q", string(got.Bytes), "answer")
		}
	})

	t.Run("closed stream returns io.EOF even when stop is closed", func(t *testing.T) {
		ch := make(chan Chunk)
		close(ch)
		fc := New(ch, nil, nil)
		stop := make(chan struct{})
		close(stop)

		_, err := fc.PeekOrStop(stop)
		if !errors.Is(err, io.EOF) {
			t.Fatalf("PeekOrStop = %v, want io.EOF", err)
		}
	})

	t.Run("flushes floor-dropped run before returning ErrStopped", func(t *testing.T) {
		ch := make(chan Chunk, 2)
		ch <- Chunk{ConnSeq: 1, Bytes: []byte("unasked-408")}
		fc := New(ch, nil, nil)
		var dropped int
		fc.DropBefore(2, func(Dropped) { dropped++ })

		stop := make(chan struct{})
		close(stop)

		_, err := fc.PeekOrStop(stop)
		if !errors.Is(err, ErrStopped) {
			t.Fatalf("PeekOrStop = %v, want ErrStopped", err)
		}
		if dropped != 1 {
			t.Fatalf("dropped callbacks = %d, want 1", dropped)
		}
	})
}
