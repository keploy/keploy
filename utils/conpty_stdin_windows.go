//go:build windows

package utils

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/windows"
)

const (
	// conptyStdinWriteChunk bounds each WriteFile call so large stdin payloads
	// (such as rendered compose YAML) stay responsive to abort/cancellation.
	conptyStdinWriteChunk = 64 << 10

	// conptyStdinAbortWait bounds how long Abort/Cleanup waits for the writer
	// goroutine to observe CancelIoEx before returning (copyLoop remains the
	// sole owner of closing writeH once started).
	conptyStdinAbortWait = 500 * time.Millisecond

	// conptyStdinCancelInterval retries CancelIoEx periodically while waiting
	// on the writer goroutine so a WriteFile that entered the kernel right
	// after the previous cancel is still unblocked promptly.
	conptyStdinCancelInterval = 25 * time.Millisecond
)

var closedConPTYStdinChan = func() chan struct{} {
	ch := make(chan struct{})
	close(ch)
	return ch
}()

// conptyStdinPipe manages a dedicated anonymous pipe used to feed raw stdin
// bytes (for example, `docker compose -f -` YAML) to a child launched inside
// ConPTY.
//
// Feeding stdin through ConPTY's own input pipe would subject the payload to
// console echo and CRLF translation, and cannot deliver EOF without closing
// the pseudo console (which sends CTRL_CLOSE_EVENT). A dedicated anonymous
// pipe preserves raw bytes verbatim and delivers clean EOF when the write end
// closes.
//
// Caller lifecycle for CreateProcess with PROC_THREAD_ATTRIBUTE_PSEUDOCONSOLE:
//  1. Call prepareConPTYStdinPipe(stdin). When len(stdin) == 0 it returns nil, nil.
//  2. Under STARTF_USESTDHANDLES, set si.StdInput = p.ReadHandle() alongside
//     explicit inheritable si.StdOutput and si.StdErr handles (the launcher's
//     child output pipe, so stdout/stderr are never null), pass BOTH
//     p.ReadHandle() and the output pipe handle in
//     PROC_THREAD_ATTRIBUTE_HANDLE_LIST, and pass inheritHandles = true to
//     CreateProcess.
//  3. If CreateProcess fails (or a suspended child is killed before Resume),
//     call p.Cleanup() (or p.Abort()) to close both handles without leaking.
//  4. Immediately after CreateProcess succeeds, call p.CloseParentRead() to
//     close the parent's copy of ReadHandle() (also closed idempotently by
//     StartCopy).
//  5. Once the child is running (immediately for non-suspended spawns, or
//     after ResumeThread succeeds for suspended spawns), call p.StartCopy() to
//     stream stdin asynchronously and close the write end for clean EOF.
//  6. To wait for full delivery to a live or slow reader without truncating
//     stdin, call p.Wait(). Call p.Cleanup() ONLY on spawn failure, Kill(), or
//     after the child process has exited (so an orphaned grandchild holding
//     stdinRead open cannot stall teardown, while a live slow reader is never
//     truncated).
type conptyStdinPipe struct {
	stdin  []byte
	readH  windows.Handle
	writeH windows.Handle

	mu          sync.Mutex
	started     bool
	writeClosed bool
	done        chan struct{}
	writeErr    error

	aborted        atomic.Bool
	closeReadOnce  sync.Once
	closeWriteOnce sync.Once
}

// prepareConPTYStdinPipe creates an anonymous pipe for raw stdin delivery when
// len(stdin) > 0, marking only the read end inheritable so the child inherits
// ReadHandle() (alongside the launcher's output handle) via
// PROC_THREAD_ATTRIBUTE_HANDLE_LIST while the write end stays private to the
// parent for clean EOF.
func prepareConPTYStdinPipe(stdin []byte) (*conptyStdinPipe, error) {
	if len(stdin) == 0 {
		return nil, nil
	}

	var readH, writeH windows.Handle
	if err := windows.CreatePipe(&readH, &writeH, nil, 0); err != nil {
		return nil, fmt.Errorf("create conpty stdin pipe: %w", err)
	}

	if err := windows.SetHandleInformation(readH, windows.HANDLE_FLAG_INHERIT, windows.HANDLE_FLAG_INHERIT); err != nil {
		_ = windows.CloseHandle(readH)
		_ = windows.CloseHandle(writeH)
		return nil, fmt.Errorf("mark conpty stdin read handle inheritable: %w", err)
	}

	payload := make([]byte, len(stdin))
	copy(payload, stdin)

	return &conptyStdinPipe{
		stdin:  payload,
		readH:  readH,
		writeH: writeH,
	}, nil
}

// ReadHandle returns the inheritable read end of the stdin pipe for
// StartupInfo.StdInput and inclusion in PROC_THREAD_ATTRIBUTE_HANDLE_LIST
// alongside the launcher's explicit StdOutput/StdErr handle.
func (p *conptyStdinPipe) ReadHandle() windows.Handle {
	if p == nil {
		return 0
	}
	return p.readH
}

// CloseParentRead idempotently closes the parent's copy of the stdin read
// handle right after CreateProcess succeeds (and is also called idempotently
// by StartCopy and Cleanup). Safe to call on a nil receiver.
func (p *conptyStdinPipe) CloseParentRead() {
	if p == nil {
		return
	}
	p.closeRead()
}

// StartCopy closes the parent's copy of the read handle (if not already
// closed) and starts an asynchronous goroutine that writes all raw stdin bytes
// to the write handle, then closes the write handle so the child observes
// clean EOF.
func (p *conptyStdinPipe) StartCopy() {
	if p == nil {
		return
	}

	p.CloseParentRead()

	p.mu.Lock()
	if p.started {
		p.mu.Unlock()
		return
	}
	if p.aborted.Load() {
		p.mu.Unlock()
		p.closeWrite()
		return
	}
	done := make(chan struct{})
	p.done = done
	p.started = true
	p.mu.Unlock()

	go p.copyLoop(done)
}

// Done returns a channel closed once the asynchronous stdin copy goroutine has
// finished and closed the write handle. If StartCopy was not called (or p is
// nil), Done returns an already-closed channel.
func (p *conptyStdinPipe) Done() <-chan struct{} {
	if p == nil {
		return closedConPTYStdinChan
	}
	p.mu.Lock()
	ch := p.done
	p.mu.Unlock()
	if ch == nil {
		return closedConPTYStdinChan
	}
	return ch
}

// Wait blocks until the asynchronous stdin copy goroutine finishes writing all
// bytes and closes the write handle, without aborting or cancelling in-flight
// writes. Use Wait (never Cleanup) when waiting for a live slow reader so
// stdin is never truncated. Safe to call on a nil receiver or before StartCopy.
func (p *conptyStdinPipe) Wait() {
	<-p.Done()
}

// Err returns any unexpected write error recorded by the copy goroutine.
// Expected pipe closures (ERROR_BROKEN_PIPE, ERROR_NO_DATA, or cancellation
// during Abort/Cleanup) return nil.
func (p *conptyStdinPipe) Err() error {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	err := p.writeErr
	p.mu.Unlock()
	return err
}

// Abort signals cancellation for any in-flight write and delegates to Cleanup
// to close handles idempotently and wait (bounded) for copyLoop to exit.
// Only call on spawn error, Kill(), or after the child process has exited.
func (p *conptyStdinPipe) Abort() {
	p.Cleanup()
}

// Cleanup idempotently closes the read handle and, if StartCopy was never
// called, closes the write handle as well. Once StartCopy launches copyLoop,
// copyLoop is the sole owner of closing writeH; Cleanup signals abort and
// retries CancelIoEx until copyLoop exits (bounded by conptyStdinAbortWait)
// without ever closing writeH while copyLoop is still running.
//
// Cleanup must ONLY be called on spawn error, Kill(), or after the child
// process has exited; calling it while the child is still actively reading
// stdin will abort pending writes. Use Wait() to await full delivery to a live
// reader. Safe before or after StartCopy and safe to call multiple times or on
// a nil receiver.
func (p *conptyStdinPipe) Cleanup() {
	if p == nil {
		return
	}

	p.aborted.Store(true)
	p.closeRead()

	p.mu.Lock()
	started := p.started
	done := p.done
	p.mu.Unlock()

	if !started || done == nil {
		p.closeWrite()
		return
	}

	// Fast path: if copyLoop already exited and closed writeH, return
	// immediately without allocating timers or issuing CancelIoEx.
	select {
	case <-done:
		return
	default:
	}

	// Single-owner handle lifetime: once StartCopy launches copyLoop, copyLoop
	// is exclusively responsible for closing p.writeH (in its deferred cleanup
	// before close(done)). Never call p.closeWrite() while done is still open,
	// preventing concurrent CloseHandle+WriteFile and Windows LIFO handle
	// recycling hazards.
	p.cancelWriteIO()

	ticker := time.NewTicker(conptyStdinCancelInterval)
	defer ticker.Stop()
	timer := time.NewTimer(conptyStdinAbortWait)
	defer timer.Stop()

	for {
		select {
		case <-done:
			return
		case <-timer.C:
			return
		case <-ticker.C:
			p.cancelWriteIO()
		}
	}
}

func (p *conptyStdinPipe) copyLoop(done chan struct{}) {
	// copyLoop is the sole owner of closing p.writeH once StartCopy succeeds;
	// close writeH before closing done so Done() observers see a closed pipe.
	defer func() {
		p.closeWrite()
		close(done)
	}()

	rem := p.stdin
	for len(rem) > 0 {
		if p.aborted.Load() {
			return
		}
		chunk := rem
		if len(chunk) > conptyStdinWriteChunk {
			chunk = chunk[:conptyStdinWriteChunk]
		}
		var written uint32
		err := windows.WriteFile(p.writeH, chunk, &written, nil)
		if written > 0 {
			rem = rem[written:]
		}
		if err != nil {
			if !isExpectedStdinPipeClose(err) && !p.aborted.Load() {
				p.mu.Lock()
				p.writeErr = err
				p.mu.Unlock()
			}
			return
		}
		if written == 0 {
			return
		}
	}
}

func (p *conptyStdinPipe) cancelWriteIO() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.writeClosed || p.writeH == 0 || p.writeH == windows.InvalidHandle {
		return
	}
	_ = windows.CancelIoEx(p.writeH, nil)
}

func (p *conptyStdinPipe) closeRead() {
	p.closeReadOnce.Do(func() {
		if p.readH != 0 && p.readH != windows.InvalidHandle {
			_ = windows.CloseHandle(p.readH)
		}
	})
}

func (p *conptyStdinPipe) closeWrite() {
	p.closeWriteOnce.Do(func() {
		p.mu.Lock()
		p.writeClosed = true
		wh := p.writeH
		p.mu.Unlock()
		if wh != 0 && wh != windows.InvalidHandle {
			_ = windows.CloseHandle(wh)
		}
	})
}

func isExpectedStdinPipeClose(err error) bool {
	return errors.Is(err, windows.ERROR_BROKEN_PIPE) ||
		errors.Is(err, windows.ERROR_NO_DATA) ||
		errors.Is(err, windows.ERROR_OPERATION_ABORTED)
}
