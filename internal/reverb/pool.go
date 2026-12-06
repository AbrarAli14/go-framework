package reverb

import (
	"bytes"
	"runtime"
	"sync"
)

// poolBatch is how many outboxes a pool goroutine takes from the ready queue
// at a time.
const poolBatch = 16

// spareBuffer is the largest write buffer a pool goroutine keeps for the
// next outbox.
const spareBuffer = 64 * 1024

// A pool writes outboxes whose connections take writes without blocking, on
// goroutines that run only while outboxes wait. It runs one for every four
// CPUs, and at least two, which leaves the rest to the goroutines that read
// connections and publish events. While its goroutines are busy, a
// connection's messages wait in its outbox and go out together in one
// write, which costs about as much as writing one, so fewer goroutines
// write more messages per write and deliver a large fanout sooner. A write
// that would block hands the outbox to a writer of its own, so a slow
// connection never holds up the others.
type pool struct {
	mu sync.Mutex
	// ready holds the outboxes waiting to be written, from head on.
	ready   []*outbox
	head    int
	running int
	limit   int
}

func newPool() *pool {
	return &pool{limit: max(2, runtime.GOMAXPROCS(0)/4)}
}

// push queues o to be written, starting a goroutine if fewer than the limit
// run. The caller marked o as writing, so it's queued at most once.
func (p *pool) push(o *outbox) {
	p.mu.Lock()
	p.ready = append(p.ready, o)
	start := p.running < p.limit
	if start {
		p.running++
	}
	p.mu.Unlock()
	if start {
		go p.run()
	}
}

func (p *pool) run() {
	batch := make([]*outbox, 0, poolBatch)
	var buf []byte
	for {
		batch = p.next(batch[:0])
		if len(batch) == 0 {
			return
		}
		for _, o := range batch {
			buf = o.writeReady(buf)
			if cap(buf) > spareBuffer {
				buf = nil
			}
		}
		clear(batch)
	}
}

// next takes the next outboxes from the ready queue into batch. When none
// wait, the goroutine stops.
func (p *pool) next(batch []*outbox) []*outbox {
	p.mu.Lock()
	defer p.mu.Unlock()
	waiting := p.ready[p.head:]
	if len(waiting) == 0 {
		p.running--
		p.ready, p.head = p.ready[:0], 0
		return batch
	}
	n := min(len(waiting), poolBatch)
	batch = append(batch, waiting[:n]...)
	clear(waiting[:n])
	p.head += n
	// Move what's left to the front once the taken outboxes fill half the
	// queue, so it doesn't grow while it never empties.
	if p.head > len(p.ready)/2 {
		p.ready = p.ready[:copy(p.ready, p.ready[p.head:])]
		p.head = 0
	}

	return batch
}

// writeReady writes what o queues without blocking, joined in buf, and
// returns buf to reuse. It hands o to a writer of its own when the
// connection is closing, can't take everything at once, or its write
// deadline from that writer passed.
func (o *outbox) writeReady(buf []byte) []byte {
	o.mu.Lock()
	if o.state != outboxOpen {
		o.mu.Unlock()
		go o.write(nil)
		return buf
	}
	frames := o.queue
	o.queue, o.spare = o.spare[:0], nil
	o.mu.Unlock()

	buf = buf[:0]
	for _, f := range frames {
		buf = append(buf, f...)
	}
	n, err := writeNow(o.raw, buf)
	if err != nil || n < len(buf) {
		go o.write(bytes.Clone(buf[n:]))
		return buf
	}

	clear(frames)
	o.mu.Lock()
	if o.spare == nil && cap(frames) <= spareCapacity {
		o.spare = frames
	}
	more := len(o.queue) > 0 || o.state != outboxOpen
	o.writing = more
	o.mu.Unlock()
	if more {
		o.pool.push(o)
	}

	return buf
}
