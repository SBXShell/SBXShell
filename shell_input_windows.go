package main

import (
	"errors"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// shellInputBufferMax bounds what the host buffers ahead of the shell and
	// children. A child that stops reading applies backpressure to the host's
	// stdin instead of making the host grow without bound.
	shellInputBufferMax = 1 << 20
	shellInputChunk     = 32 * 1024
	shellForwardChunk   = 4 * 1024
)

// shellInputPump is the host's single reader of its own stdin. The shell REPL
// consumes command lines from it, while an external child receives the same
// stream through the worker's relay pipe. Anything the child does not consume
// is restored to this pump after the worker exits, so later command lines are
// never lost to read-ahead.
type shellInputPump struct {
	mu   sync.Mutex
	cond *sync.Cond
	buf  []byte
	eof  bool
	err  error
}

func newShellInputPump(in io.Reader) *shellInputPump {
	p := &shellInputPump{}
	p.cond = sync.NewCond(&p.mu)
	go p.readLoop(in)
	return p
}

func (p *shellInputPump) readLoop(in io.Reader) {
	chunk := make([]byte, shellInputChunk)
	for {
		p.mu.Lock()
		for len(p.buf) >= shellInputBufferMax && !p.eof && p.err == nil {
			p.cond.Wait()
		}
		if p.eof || p.err != nil {
			p.mu.Unlock()
			return
		}
		p.mu.Unlock()

		n, err := in.Read(chunk)
		p.mu.Lock()
		if n > 0 {
			p.buf = append(p.buf, chunk[:n]...)
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				p.eof = true
			} else {
				p.err = err
			}
		}
		p.cond.Broadcast()
		p.mu.Unlock()
		if err != nil {
			return
		}
		if n == 0 {
			time.Sleep(time.Millisecond)
		}
	}
}

// Read serves the outer REPL. Callers read command lines without read-ahead,
// so bytes after the newline stay in this shared buffer for a child.
func (p *shellInputPump) Read(b []byte) (int, error) {
	if len(b) == 0 {
		return 0, nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for len(p.buf) == 0 && !p.eof && p.err == nil {
		p.cond.Wait()
	}
	if len(p.buf) > 0 {
		n := copy(b, p.buf)
		p.buf = p.buf[n:]
		if len(p.buf) == 0 {
			p.buf = p.buf[:0]
		}
		p.cond.Broadcast()
		return n, nil
	}
	if p.err != nil {
		return 0, p.err
	}
	return 0, io.EOF
}

// restore puts unread worker-pipe bytes and the forwarder's unwritten suffix
// back in front of anything the host read while the command was running.
// unread came from the worker pipe, so it precedes the suffix that never left
// the forwarder.
func (p *shellInputPump) restore(unread, unwritten []byte) {
	total := len(unread) + len(unwritten) + len(p.buf)
	if total == 0 {
		return
	}
	p.mu.Lock()
	next := make([]byte, 0, total)
	next = append(next, unread...)
	next = append(next, unwritten...)
	next = append(next, p.buf...)
	p.buf = next
	p.cond.Broadcast()
	p.mu.Unlock()
}

type shellInputForwarder struct {
	pump      *shellInputPump
	dst       *os.File
	stop      atomic.Bool
	done      chan struct{}
	errCh     chan error
	closeOnce sync.Once
	mu        sync.Mutex
	unwritten []byte
	err       error
}

// startForward starts relaying the pump's buffered stdin into dst until the
// host's stdin reaches EOF or the caller stops it. The forwarder owns closing
// dst; it closes it on host EOF so children observe EOF too.
func (p *shellInputPump) startForward(dst *os.File) *shellInputForwarder {
	f := &shellInputForwarder{
		pump:  p,
		dst:   dst,
		done:  make(chan struct{}),
		errCh: make(chan error, 1),
	}
	go f.run()
	return f
}

func (f *shellInputForwarder) run() {
	defer close(f.done)
	for {
		p := f.pump
		p.mu.Lock()
		for len(p.buf) == 0 && !p.eof && p.err == nil && !f.stop.Load() {
			p.cond.Wait()
		}
		if f.stop.Load() {
			p.mu.Unlock()
			return
		}
		if len(p.buf) == 0 {
			if p.err != nil {
				err := p.err
				p.mu.Unlock()
				f.setErr(err)
				return
			}
			if p.eof {
				p.mu.Unlock()
				f.closeDst()
				return
			}
			p.mu.Unlock()
			continue
		}
		n := len(p.buf)
		if n > shellForwardChunk {
			n = shellForwardChunk
		}
		chunk := make([]byte, n)
		copy(chunk, p.buf[:n])
		p.buf = p.buf[n:]
		if len(p.buf) == 0 {
			p.buf = p.buf[:0]
		}
		p.cond.Broadcast()
		p.mu.Unlock()

		written := 0
		for written < len(chunk) {
			if f.stop.Load() {
				f.saveUnwritten(chunk[written:])
				return
			}
			n, err := f.dst.Write(chunk[written:])
			written += n
			if err != nil {
				f.saveUnwritten(chunk[written:])
				if !f.stop.Load() {
					f.setErr(err)
				}
				return
			}
			if n == 0 {
				f.saveUnwritten(chunk[written:])
				if !f.stop.Load() {
					f.setErr(io.ErrShortWrite)
				}
				return
			}
		}
	}
}

func (f *shellInputForwarder) closeDst() {
	f.closeOnce.Do(func() {
		_ = f.dst.Close()
	})
}

func (f *shellInputForwarder) saveUnwritten(p []byte) {
	if len(p) == 0 {
		return
	}
	f.mu.Lock()
	f.unwritten = append(f.unwritten, p...)
	f.mu.Unlock()
}

func (f *shellInputForwarder) setErr(err error) {
	f.mu.Lock()
	if f.err == nil {
		f.err = err
	}
	f.mu.Unlock()
	select {
	case f.errCh <- err:
	default:
	}
}

// stopAndTake ends the relay and returns bytes it took from the pump but could
// not write. Closing dst unblocks a write that is waiting on a full pipe.
func (f *shellInputForwarder) stopAndTake() ([]byte, error) {
	f.stop.Store(true)
	f.closeDst()
	f.pump.mu.Lock()
	f.pump.cond.Broadcast()
	f.pump.mu.Unlock()
	<-f.done
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]byte(nil), f.unwritten...), f.err
}
