// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package conduit

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/conduit/transport"
	conduitv1 "github.com/GoogleCloudPlatform/scion/proto/conduit/v1"
)

// TestMaxConcurrentStreams: peer-opened streams beyond the limit are
// refused with 4400; a finished stream frees its slot (1a-r1-F5).
func TestMaxConcurrentStreams(t *testing.T) {
	// The handler never decides: streams stay opening, holding slots. It
	// runs once the stream is in the table, so each entry means one more
	// open stream; its ctx ends when the stream ends.
	entered := make(chan context.Context, 4)
	hold := StreamHandlerFunc(func(ctx context.Context, _ *conduitv1.StreamOpen, _ PendingStream) error {
		entered <- ctx
		return nil
	})
	p := newPair(t, Config{}, Config{StreamHandler: hold, MaxConcurrentStreams: 2})
	var cancels []context.CancelFunc
	defer func() {
		for _, c := range cancels {
			c()
		}
	}()
	open := func() {
		ctx, cancel := context.WithCancel(context.Background())
		cancels = append(cancels, cancel)
		go func() { _, _ = p.dialer.OpenStream(ctx, tcpOpen()) }()
	}
	open()
	open()
	held := []context.Context{recvEntered(t, p, entered), recvEntered(t, p, entered)}
	if n := p.relay.Stats().OpenStreams; n != 2 {
		t.Fatalf("%d open streams, want 2", n)
	}
	if _, err := p.dialer.OpenStream(context.Background(), tcpOpen()); CodeOf(err, 0) != CloseProtocolError {
		t.Fatalf("third stream err = %v, want 4400", err)
	}
	cancels[0]() // 4499: the relay forgets the stream
	select {
	case <-held[0].Done():
	case <-held[1].Done():
	case <-time.After(waitTimeout):
		t.Fatal("cancelled stream's handler context not done")
	}
	// The handler context ends just before the stream leaves the table.
	eventually(t, "slot freed", func() bool { return p.relay.Stats().OpenStreams == 1 })
	open()
	recvEntered(t, p, entered)
	if n := p.relay.Stats().OpenStreams; n != 2 {
		t.Fatalf("%d open streams after reusing the slot, want 2", n)
	}
}

// recvEntered waits for the next stream handler entry on the relay,
// failing if the relay session ends first.
func recvEntered(t *testing.T, p *pair, entered <-chan context.Context) context.Context {
	t.Helper()
	return recvEnteredOn(t, p.relay, entered)
}

// recvEnteredOn waits for the next stream handler entry on s, failing if
// s ends first.
func recvEnteredOn(t *testing.T, s *session, entered <-chan context.Context) context.Context {
	t.Helper()
	select {
	case ctx := <-entered:
		return ctx
	case <-s.Done():
		t.Fatalf("session ended: %v", s.Err())
	case <-time.After(waitTimeout):
		t.Fatal("stream handler not entered")
	}
	return nil
}

// TestOpenStreamConcurrentIDsInOrder: StreamOpen frames from concurrent
// OpenStream calls reach the peer in stream-id order, so the peer (which
// refuses an id not above the last one) keeps the session. With both sides
// opening at once, each side's ids arrive in order.
//
// The race needs openers running in parallel, so the test raises
// GOMAXPROCS to at least 4 for its duration. GOMAXPROCS is process-wide,
// so this test must not use t.Parallel.
func TestOpenStreamConcurrentIDsInOrder(t *testing.T) {
	if prev := runtime.GOMAXPROCS(0); prev < 4 {
		runtime.GOMAXPROCS(4)
		t.Cleanup(func() { runtime.GOMAXPROCS(prev) })
	}
	const n = 64
	for _, tc := range []struct {
		name                    string
		dialerOpens, relayOpens bool
	}{
		{name: "dialer opens", dialerOpens: true},
		{name: "relay opens", relayOpens: true},
		{name: "both sides open", dialerOpens: true, relayOpens: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dcfg, dIDs, dEntered := recordOpens(n)
			rcfg, rIDs, rEntered := recordOpens(n)
			p := newPair(t, dcfg, rcfg)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			start := make(chan struct{})
			opens := func(s *session) {
				for range n {
					go func() {
						<-start
						_, _ = s.OpenStream(ctx, tcpOpen())
					}()
				}
			}
			if tc.dialerOpens {
				opens(p.dialer)
			}
			if tc.relayOpens {
				opens(p.relay)
			}
			close(start)
			// Each side's handler entries count the streams it accepted
			// from the other; either session ending fails the test.
			for range n {
				if tc.dialerOpens {
					recvEntered(t, p, rEntered)
				}
				if tc.relayOpens {
					recvEnteredOn(t, p.dialer, dEntered)
				}
			}
			if tc.dialerOpens {
				assertInOrder(t, "relay saw from dialer", rIDs, n)
			}
			if tc.relayOpens {
				assertInOrder(t, "dialer saw from relay", dIDs, n)
			}
			for name, s := range map[string]*session{"dialer": p.dialer, "relay": p.relay} {
				select {
				case <-s.Done():
					t.Fatalf("%s session ended: %v", name, s.Err())
				default:
				}
			}
		})
	}
}

// openIDs records the stream ids of inbound StreamOpen frames.
type openIDs struct {
	mu  sync.Mutex
	ids []uint32
}

// recordOpens returns a Config whose stream handler holds each stream
// (signalling entry) and whose interceptor records inbound StreamOpen ids.
func recordOpens(n int) (Config, *openIDs, chan context.Context) {
	rec := &openIDs{}
	entered := make(chan context.Context, n)
	return Config{
		MaxConcurrentStreams: n,
		StreamHandler: StreamHandlerFunc(func(ctx context.Context, _ *conduitv1.StreamOpen, _ PendingStream) error {
			entered <- ctx
			return nil
		}),
		Interceptor: func(dir Direction, f *conduitv1.Frame) []*conduitv1.Frame {
			if o := f.GetStreamOpen(); dir == Inbound && o != nil {
				rec.mu.Lock()
				rec.ids = append(rec.ids, o.GetStreamId())
				rec.mu.Unlock()
			}
			return []*conduitv1.Frame{f}
		},
	}, rec, entered
}

func assertInOrder(t *testing.T, what string, rec *openIDs, n int) {
	t.Helper()
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.ids) != n {
		t.Fatalf("%s: %d StreamOpen frames, want %d", what, len(rec.ids), n)
	}
	for i := 1; i < len(rec.ids); i++ {
		if rec.ids[i] <= rec.ids[i-1] {
			t.Fatalf("%s: StreamOpen ids out of order: %v", what, rec.ids)
		}
	}
}

// TestOpenStreamBlockedOpenReleases: while one OpenStream is stuck
// queueing its StreamOpen (the outbound buffer is full), another opener
// waiting its turn still returns on its own ctx, and the stuck one returns
// on its ctx or when the session ends; neither keeps the other waiting.
func TestOpenStreamBlockedOpenReleases(t *testing.T) {
	type result struct{ err error }
	for _, tc := range []struct {
		name string
		run  func(t *testing.T, s *session, holder, waiter <-chan result, cancelHolder, cancelWaiter context.CancelFunc)
	}{
		{
			name: "waiter's ctx",
			run: func(t *testing.T, _ *session, holder, waiter <-chan result, _, cancelWaiter context.CancelFunc) {
				cancelWaiter()
				if r := recvResult(t, waiter); !errors.Is(r.err, context.Canceled) {
					t.Fatalf("waiter err = %v, want context.Canceled", r.err)
				}
				select {
				case r := <-holder:
					t.Fatalf("holder returned %v while the buffer is still full", r.err)
				default:
				}
			},
		},
		{
			name: "holder's ctx",
			run: func(t *testing.T, s *session, holder, waiter <-chan result, cancelHolder, cancelWaiter context.CancelFunc) {
				cancelHolder()
				if r := recvResult(t, holder); !errors.Is(r.err, context.Canceled) {
					t.Fatalf("holder err = %v, want context.Canceled", r.err)
				}
				// The waiter now holds the turn and is stuck queueing in
				// its place (its stream is added under the open lock
				// before it queues); its own ctx still releases it.
				eventually(t, "waiter queueing", func() bool { return s.Stats().OpenStreams == 1 })
				cancelWaiter()
				if r := recvResult(t, waiter); !errors.Is(r.err, context.Canceled) {
					t.Fatalf("waiter err = %v, want context.Canceled", r.err)
				}
			},
		},
		{
			name: "session ends",
			run: func(t *testing.T, s *session, holder, waiter <-chan result, _, _ context.CancelFunc) {
				_ = s.Close()
				for name, ch := range map[string]<-chan result{"holder": holder, "waiter": waiter} {
					if r := recvResult(t, ch); !errors.Is(r.err, ErrSessionClosed) {
						t.Fatalf("%s err = %v, want ErrSessionClosed", name, r.err)
					}
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// A small budget and a peer that never reads: the writer blocks
			// on the first frame and the next one fills the buffer.
			dequeued := make(chan struct{}, 1)
			icpt := func(dir Direction, f *conduitv1.Frame) []*conduitv1.Frame {
				if dir == Outbound && f.GetRpcRequest() != nil {
					select {
					case dequeued <- struct{}{}:
					default:
					}
				}
				return []*conduitv1.Frame{f}
			}
			s, _ := dialAgainstRaw(t, Config{BufferBudget: 1024, Interceptor: icpt}, transport.MemoryOptions{Buffer: 0})
			callCtx, cancelCalls := context.WithCancel(context.Background())
			defer cancelCalls()
			body := bytes.Repeat([]byte("x"), 1500)
			go func() { _, _ = s.Call(callCtx, &conduitv1.RpcRequest{RequestId: "r1", Body: body}) }()
			select {
			case <-dequeued:
			case <-time.After(waitTimeout):
				t.Fatal("writer did not take the first frame")
			}
			go func() { _, _ = s.Call(callCtx, &conduitv1.RpcRequest{RequestId: "r2", Body: body}) }()
			eventually(t, "buffer filled", func() bool { return s.Stats().QueuedControlBytes > 0 })

			open := func(ctx context.Context) <-chan result {
				ch := make(chan result, 1)
				go func() {
					_, err := s.OpenStream(ctx, tcpOpen())
					ch <- result{err}
				}()
				return ch
			}
			hctx, cancelHolder := context.WithCancel(context.Background())
			defer cancelHolder()
			holder := open(hctx)
			eventually(t, "holder has the open turn", func() bool { return len(s.openLock) == 1 })
			wctx, cancelWaiter := context.WithCancel(context.Background())
			defer cancelWaiter()
			waiter := open(wctx)
			tc.run(t, s, holder, waiter, cancelHolder, cancelWaiter)
		})
	}
}

func recvResult[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case r := <-ch:
		return r
	case <-time.After(waitTimeout):
		t.Fatal("OpenStream did not return")
	}
	var zero T
	return zero
}

// TestMaxConcurrentRPCs: inbound RPCs beyond the limit are answered 429.
func TestMaxConcurrentRPCs(t *testing.T) {
	h := newBlockingRPC()
	p := newPair(t, Config{}, Config{RPCHandler: h, MaxConcurrentRPCs: 1})
	first := goCall(p.dialer)
	h.waitEntered(t)
	resp, err := p.dialer.Call(context.Background(), &conduitv1.RpcRequest{})
	if err != nil || resp.GetStatus() != 429 {
		t.Fatalf("second call = %v, %v; want 429", resp, err)
	}
	close(h.release)
	if r := waitCall(t, first); r.err != nil || r.resp.GetStatus() != 200 {
		t.Fatalf("first call = %v, %v", r.resp, r.err)
	}
}

// TestMaxConcurrentRPCs_SlotReleasedBeforeReply: a caller strictly bounded to
// MaxConcurrentRPCs in-flight calls must never see a spurious 429 when sending
// the next RPC immediately after receiving a reply.
func TestMaxConcurrentRPCs_SlotReleasedBeforeReply(t *testing.T) {
	t.Run("deterministic_at_writer_claim", func(t *testing.T) {
		var calls atomic.Int32
		firstRan := make(chan struct{})
		secondEntered := make(chan struct{})
		h := RPCHandlerFunc(func(context.Context, *conduitv1.RpcRequest) *conduitv1.RpcResponse {
			switch calls.Add(1) {
			case 1:
				close(firstRan)
			case 2:
				close(secondEntered)
			}
			return &conduitv1.RpcResponse{Status: 200}
		})
		pingAtWriter := make(chan struct{})
		releasePing := make(chan struct{})
		replyAtWriter := make(chan struct{})
		releaseReply := make(chan struct{})
		var pingOnce, replyOnce, releasePingOnce, releaseReplyOnce sync.Once
		ic := func(dir Direction, f *conduitv1.Frame) []*conduitv1.Frame {
			if dir == Outbound && f.GetPing() != nil {
				pingOnce.Do(func() {
					close(pingAtWriter)
					<-releasePing
				})
			}
			if dir == Outbound && f.GetRpcResponse() != nil && f.GetRpcResponse().GetStatus() == 200 {
				replyOnce.Do(func() {
					close(replyAtWriter)
					<-releaseReply
				})
			}
			return []*conduitv1.Frame{f}
		}
		p := newPair(t, Config{}, Config{RPCHandler: h, MaxConcurrentRPCs: 1, Interceptor: ic, WriteWait: time.Hour})
		defer releasePingOnce.Do(func() { close(releasePing) })
		defer releaseReplyOnce.Do(func() { close(releaseReply) })

		// Phase 1: stall writeLoop on a Ping so the first reply queues behind it
		// unclaimed. The slot must remain occupied until writeLoop claims the reply
		// (releasing after enqueue/before claim would let a second call slip in).
		p.relay.sendInternal(&conduitv1.Frame{Body: &conduitv1.Frame_Ping{Ping: &conduitv1.Ping{Nonce: 1}}})
		select {
		case <-pingAtWriter:
		case <-time.After(5 * time.Second):
			t.Fatal("ping did not reach writer")
		}

		first := goCall(p.dialer)
		select {
		case <-firstRan:
		case <-time.After(5 * time.Second):
			t.Fatal("first handler did not run")
		}
		eventually(t, "first reply queued behind ping", func() bool {
			return p.relay.Stats().QueuedControlBytes > 0
		})
		// While the first reply is queued and unclaimed, a concurrent call must
		// be refused with 429 (not admitted into the handler).
		excess := goCall(p.dialer)
		eventually(t, "excess call queued 429 while first reply unclaimed", func() bool {
			// Wait until the relay has read and handled the excess request.
			return calls.Load() >= 2 || p.relay.Stats().QueuedControlBytes > 30
		})
		p.relay.mu.Lock()
		queuedInFlight := len(p.relay.inboundRPC)
		p.relay.mu.Unlock()
		if queuedInFlight != 1 || calls.Load() != 1 {
			t.Fatalf("while first reply unclaimed: len(inboundRPC)=%d calls=%d; want 1, 1", queuedInFlight, calls.Load())
		}

		// Phase 2: unblock the Ping so writeLoop claims the first reply frame
		// (and stalls in Interceptor before WriteFrame). At that exact point the
		// slot must already be free so a new call is admitted immediately.
		releasePingOnce.Do(func() { close(releasePing) })
		select {
		case <-replyAtWriter:
		case <-time.After(5 * time.Second):
			t.Fatal("first reply did not reach writer")
		}

		p.relay.mu.Lock()
		inFlight := len(p.relay.inboundRPC)
		p.relay.mu.Unlock()
		if inFlight != 0 {
			t.Fatalf("len(inboundRPC) at writer = %d; want 0 (slot not released before write)", inFlight)
		}

		second := goCall(p.dialer)
		select {
		case <-secondEntered:
		case <-time.After(5 * time.Second):
			t.Fatal("second call was not admitted after first reply was claimed by writer")
		}

		releaseReplyOnce.Do(func() { close(releaseReply) })
		if r := waitCall(t, first); r.err != nil || r.resp.GetStatus() != 200 {
			t.Fatalf("first call = %v, %v; want 200", r.resp, r.err)
		}
		if r := waitCall(t, excess); r.err != nil || r.resp.GetStatus() != 429 {
			t.Fatalf("excess call while reply unclaimed = %v, %v; want 429", r.resp, r.err)
		}
		if r := waitCall(t, second); r.err != nil || r.resp.GetStatus() != 200 {
			t.Fatalf("second call = %v, %v; want 200", r.resp, r.err)
		}
	})

	t.Run("concurrent_at_cap_no_429", func(t *testing.T) {
		const maxConc = 8
		h := RPCHandlerFunc(func(context.Context, *conduitv1.RpcRequest) *conduitv1.RpcResponse {
			return &conduitv1.RpcResponse{Status: 200}
		})
		p := newPair(t, Config{}, Config{RPCHandler: h, MaxConcurrentRPCs: maxConc})
		errCh := make(chan error, maxConc)
		var wg sync.WaitGroup
		for w := range maxConc {
			wg.Add(1)
			go func(worker int) {
				defer wg.Done()
				for i := range 250 {
					resp, err := p.dialer.Call(context.Background(), &conduitv1.RpcRequest{})
					if err != nil {
						errCh <- fmt.Errorf("worker %d call %d: err = %v", worker, i, err)
						return
					}
					if resp.GetStatus() != 200 {
						errCh <- fmt.Errorf("worker %d call %d: status = %d; want 200", worker, i, resp.GetStatus())
						return
					}
				}
			}(w)
		}
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatal(err)
		}
	})
}

// TestMaxConcurrentRPCs_ReplyBacklogBounded: when the outbound writer is
// stalled, queued/blocked RPC replies remain counted against MaxConcurrentRPCs
// so inbound handlers and reply memory cannot grow without bound.
func TestMaxConcurrentRPCs_ReplyBacklogBounded(t *testing.T) {
	var ran atomic.Int32
	h := RPCHandlerFunc(func(context.Context, *conduitv1.RpcRequest) *conduitv1.RpcResponse {
		ran.Add(1)
		return &conduitv1.RpcResponse{Status: 200, Body: make([]byte, 4096)}
	})
	var inboundReqs atomic.Int32
	atWriter := make(chan struct{})
	release := make(chan struct{})
	var interceptOnce sync.Once
	var releaseOnce sync.Once
	ic := func(dir Direction, f *conduitv1.Frame) []*conduitv1.Frame {
		if dir == Inbound && f.GetRpcRequest() != nil {
			inboundReqs.Add(1)
		}
		if dir == Outbound && f.GetRpcResponse() != nil && f.GetRpcResponse().GetStatus() == 200 {
			interceptOnce.Do(func() {
				close(atWriter)
				<-release
			})
		}
		return []*conduitv1.Frame{f}
	}
	p := newPair(t, Config{}, Config{RPCHandler: h, MaxConcurrentRPCs: 1, BufferBudget: 1024, Interceptor: ic, WriteWait: time.Hour})
	defer releaseOnce.Do(func() { close(release) })

	const totalCalls = 50
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	var okCount, tooManyCount atomic.Int32
	var wg sync.WaitGroup
	for range totalCalls {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := p.dialer.Call(ctx, &conduitv1.RpcRequest{})
			if err != nil {
				return
			}
			switch resp.GetStatus() {
			case 200:
				okCount.Add(1)
			case 429:
				tooManyCount.Add(1)
			}
		}()
	}

	select {
	case <-atWriter:
	case <-time.After(5 * time.Second):
		t.Fatal("first reply did not reach writer")
	}
	// Wait until all 50 requests have been read by the relay while the writer
	// is still stalled. At most 2 handlers may run: 1 held at Interceptor whose
	// slot was claimed + 1 holding the single MaxConcurrentRPCs slot while its
	// reply waits on the stalled writer/BufferBudget. The remaining 48 must be
	// refused with 429 (queued behind the stalled writer).
	eventually(t, "all requests read by relay while writer stalled", func() bool {
		return inboundReqs.Load() == totalCalls
	})
	if n := ran.Load(); n > 2 {
		t.Fatalf("cap exceeded: %d handlers ran while replies were unsent (want <= 2)", n)
	}

	releaseOnce.Do(func() { close(release) })
	wg.Wait()
	if got := okCount.Load(); got < 1 || got > 2 {
		t.Fatalf("ok responses = %d; want 1..2", got)
	}
	if got := okCount.Load() + tooManyCount.Load(); got != totalCalls {
		t.Fatalf("ok (%d) + 429 (%d) = %d; want %d", okCount.Load(), tooManyCount.Load(), got, totalCalls)
	}
}

// TestMaxConcurrentRPCs_DrainDeliversQueuedReply: a draining session must not
// close while an inbound RPC reply is queued in the scheduler, and must write
// the reply before closing as drained.
func TestMaxConcurrentRPCs_DrainDeliversQueuedReply(t *testing.T) {
	handlerRan := make(chan struct{})
	h := RPCHandlerFunc(func(context.Context, *conduitv1.RpcRequest) *conduitv1.RpcResponse {
		close(handlerRan)
		return &conduitv1.RpcResponse{Status: 200, Body: []byte("drained-ok")}
	})
	pingAtWriter := make(chan struct{})
	releasePing := make(chan struct{})
	var pingOnce sync.Once
	var releaseOnce sync.Once
	ic := func(dir Direction, f *conduitv1.Frame) []*conduitv1.Frame {
		if dir == Outbound && f.GetPing() != nil {
			pingOnce.Do(func() {
				close(pingAtWriter)
				<-releasePing
			})
		}
		return []*conduitv1.Frame{f}
	}
	p := newPair(t, Config{}, Config{RPCHandler: h, MaxConcurrentRPCs: 1, Interceptor: ic, WriteWait: time.Hour})
	defer releaseOnce.Do(func() { close(releasePing) })

	// Stall writeLoop on an outbound Ping so the RPC reply queues behind it
	// without being claimed yet.
	p.relay.sendInternal(&conduitv1.Frame{Body: &conduitv1.Frame_Ping{Ping: &conduitv1.Ping{Nonce: 1}}})
	select {
	case <-pingAtWriter:
	case <-time.After(5 * time.Second):
		t.Fatal("ping did not reach writer")
	}

	call := goCall(p.dialer)
	select {
	case <-handlerRan:
	case <-time.After(5 * time.Second):
		t.Fatal("handler did not run")
	}
	// Wait until the reply is queued behind the blocked Ping (inboundRPC still
	// holds the request and scheduler has a queued control frame).
	eventually(t, "rpc reply queued in scheduler", func() bool {
		return p.relay.Stats().QueuedControlBytes > 0
	})

	// Initiate drain while the reply is queued and unclaimed.
	if err := p.relay.GoAway(GoAwayOptions{Code: CloseRelayRestart, Reason: "draining", DrainDeadline: 5 * time.Second}); err != nil {
		t.Fatalf("GoAway: %v", err)
	}
	p.relay.mu.Lock()
	closingEarly := p.relay.closing
	p.relay.mu.Unlock()
	if closingEarly {
		t.Fatal("draining session queued close-after-flush while inbound RPC reply was still unclaimed")
	}
	select {
	case <-p.relay.Done():
		t.Fatal("session closed before queued RPC reply was written")
	default:
	}

	// Unblock writeLoop: Ping writes, then RPC reply is claimed (triggering
	// closeIfDrained -> sentinel queued behind reply), then reply writes, then
	// session closes cleanly as drained.
	releaseOnce.Do(func() { close(releasePing) })
	r := waitCall(t, call)
	if r.err != nil || r.resp.GetStatus() != 200 || string(r.resp.GetBody()) != "drained-ok" {
		t.Fatalf("call during drain = %v, %v; want 200 drained-ok", r.resp, r.err)
	}
	select {
	case <-p.relay.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("draining session did not close after queued reply was written")
	}
}

// TestMaxConcurrentRPCs_CloseWhileReplyQueued: closing a session while replies
// are queued or blocked on BufferBudget cleans up inboundRPC cleanly without
// leaking slots or double-releasing.
func TestMaxConcurrentRPCs_CloseWhileReplyQueued(t *testing.T) {
	var entered atomic.Int32
	h := RPCHandlerFunc(func(context.Context, *conduitv1.RpcRequest) *conduitv1.RpcResponse {
		entered.Add(1)
		return &conduitv1.RpcResponse{Status: 200, Body: make([]byte, 4096)}
	})
	atWriter := make(chan struct{})
	release := make(chan struct{})
	var interceptOnce sync.Once
	var releaseOnce sync.Once
	ic := func(dir Direction, f *conduitv1.Frame) []*conduitv1.Frame {
		if dir == Outbound && f.GetRpcResponse() != nil && f.GetRpcResponse().GetStatus() == 200 {
			interceptOnce.Do(func() {
				close(atWriter)
				<-release
			})
		}
		return []*conduitv1.Frame{f}
	}
	p := newPair(t, Config{}, Config{RPCHandler: h, MaxConcurrentRPCs: 1, BufferBudget: 1024, Interceptor: ic, WriteWait: time.Hour})
	defer releaseOnce.Do(func() { close(release) })

	c1 := goCall(p.dialer)
	select {
	case <-atWriter:
	case <-time.After(5 * time.Second):
		t.Fatal("first reply did not reach writer")
	}
	c2 := goCall(p.dialer)
	eventually(t, "second handler entered while first reply stalled", func() bool {
		return entered.Load() == 2
	})

	// Close the relay session while c2's reply is queued/blocked on BufferBudget.
	_ = p.relay.Close()
	releaseOnce.Do(func() { close(release) })

	select {
	case <-p.relay.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("relay did not close")
	}
	_ = waitCall(t, c1)
	_ = waitCall(t, c2)

	p.relay.mu.Lock()
	remaining := len(p.relay.inboundRPC)
	p.relay.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("len(inboundRPC) after close = %d; want 0", remaining)
	}
}

// TestAuthRefreshSerialised: refreshes are validated one at a time, and
// those arriving during a validation collapse to the latest.
func TestAuthRefreshSerialised(t *testing.T) {
	p := newPair(t, Config{}, Config{})
	release := make(chan struct{})
	entered := make(chan struct{}, 4)
	var inFlight, maxInFlight atomic.Int32
	p.adm.mu.Lock()
	p.adm.refreshFn = func(ar *conduitv1.AuthRefresh) error {
		n := inFlight.Add(1)
		defer inFlight.Add(-1)
		if n > maxInFlight.Load() {
			maxInFlight.Store(n)
		}
		entered <- struct{}{}
		if string(ar.GetCredential()) == "1" {
			<-release
		}
		return nil
	}
	p.adm.mu.Unlock()
	for _, c := range []string{"1", "2", "3"} {
		if err := p.dialer.RefreshAuth([]byte(c), 0); err != nil {
			t.Fatal(err)
		}
	}
	<-entered
	eventually(t, "later refreshes queued", func() bool {
		p.relay.mu.Lock()
		defer p.relay.mu.Unlock()
		return p.relay.refreshNext != nil && string(p.relay.refreshNext.GetCredential()) == "3"
	})
	close(release)
	eventually(t, "refreshes validated", func() bool {
		p.relay.mu.Lock()
		defer p.relay.mu.Unlock()
		return !p.relay.refreshing
	})
	p.adm.mu.Lock()
	var got []string
	for _, ar := range p.adm.refreshes {
		got = append(got, string(ar.GetCredential()))
	}
	p.adm.mu.Unlock()
	if strings.Join(got, ",") != "1,3" {
		t.Fatalf("validated %v, want [1 3] (2 superseded)", got)
	}
	if maxInFlight.Load() != 1 {
		t.Fatalf("%d refreshes validated concurrently", maxInFlight.Load())
	}
}

// TestSessionCloseWithCode: CloseWithCode ends the session at once with
// the code on both sides and on every stream (1a-r1-F6).
func TestSessionCloseWithCode(t *testing.T) {
	accepted := make(chan Stream, 1)
	p := newPair(t, Config{}, Config{StreamHandler: acceptAll(accepted)})
	opener, err := p.dialer.OpenStream(context.Background(), tcpOpen())
	if err != nil {
		t.Fatal(err)
	}
	recvStream(t, accepted)
	var ls LocalSession = p.relay
	if err := ls.CloseWithCode(CloseForbidden, "revoked"); err != nil {
		t.Fatal(err)
	}
	if err := waitDone(t, p.relay); CodeOf(err, 0) != CloseForbidden {
		t.Fatalf("relay err = %v, want 4403", err)
	}
	err = waitDone(t, p.dialer)
	var ce *CloseError
	if !errors.As(err, &ce) || ce.Code != CloseForbidden || ce.Reason != "revoked" {
		t.Fatalf("dialer err = %v, want 4403 revoked", err)
	}
	if _, err := opener.Read(make([]byte, 1)); CodeOf(err, 0) != CloseForbidden {
		t.Fatalf("stream read err = %v, want 4403", err)
	}
	if err := ls.CloseWithCode(CloseForbidden, ""); err != ErrSessionClosed {
		t.Fatalf("second CloseWithCode = %v, want ErrSessionClosed", err)
	}
}

// TestStreamResizeDelivered: inbound StreamResize reaches the stream's
// Resizes channel, coalesced to the latest size, and the channel closes
// with the stream (1a-r1-F7).
func TestStreamResizeDelivered(t *testing.T) {
	accepted := make(chan Stream, 1)
	p := newPair(t, Config{}, Config{StreamHandler: acceptAll(accepted)})
	opener, err := p.dialer.OpenStream(context.Background(), &conduitv1.StreamOpen{Kind: conduitv1.StreamKind_STREAM_KIND_PTY})
	if err != nil {
		t.Fatal(err)
	}
	target := recvStream(t, accepted).(Resizable)
	if err := opener.Resize(80, 24); err != nil {
		t.Fatal(err)
	}
	if err := opener.Resize(120, 40); err != nil {
		t.Fatal(err)
	}
	deadline := time.After(waitTimeout)
	for got := (WindowSize{}); got != (WindowSize{Cols: 120, Rows: 40}); {
		select {
		case got = <-target.Resizes():
		case <-deadline:
			t.Fatalf("latest size never delivered (last %v)", got)
		}
	}

	// Coalescing and clamping, without a consumer.
	st := target.(*stream)
	st.deliverResize(1, 2)
	st.deliverResize(70000, 5)
	if got := <-target.Resizes(); got != (WindowSize{Cols: 0xFFFF, Rows: 5}) {
		t.Fatalf("coalesced size %v", got)
	}

	_ = opener.Close()
	select {
	case _, ok := <-target.Resizes():
		if ok {
			t.Fatal("unexpected size after close")
		}
	case <-time.After(waitTimeout):
		t.Fatal("Resizes not closed when the stream ended")
	}
}

// TestRPCFrameLimit413: an RPC whose encoded frame exceeds MaxRPCFrame
// (here through its headers, with a legal body) is answered 413 locally,
// on the request and the response side, and the session survives
// (1a-r1-F8).
func TestRPCFrameLimit413(t *testing.T) {
	var calls atomic.Int32
	bigHeaders := map[string]string{"x-big": strings.Repeat("h", 300*1024)}
	h := RPCHandlerFunc(func(_ context.Context, req *conduitv1.RpcRequest) *conduitv1.RpcResponse {
		calls.Add(1)
		if req.GetPath() == "/big-response" {
			return &conduitv1.RpcResponse{Status: 200, Headers: bigHeaders, Body: bytes.Repeat([]byte{'b'}, MaxRPCBody)}
		}
		return &conduitv1.RpcResponse{Status: 200}
	})
	p := newPair(t, Config{}, Config{RPCHandler: h})

	resp, err := p.dialer.Call(context.Background(), &conduitv1.RpcRequest{Path: "/x", Headers: bigHeaders, Body: bytes.Repeat([]byte{'a'}, MaxRPCBody)})
	if err != nil || resp.GetStatus() != 413 {
		t.Fatalf("oversized request = %v, %v; want 413", resp, err)
	}
	if calls.Load() != 0 {
		t.Fatal("oversized request reached the handler")
	}
	resp, err = p.dialer.Call(context.Background(), &conduitv1.RpcRequest{Path: "/big-response"})
	if err != nil || resp.GetStatus() != 413 {
		t.Fatalf("oversized response = %v, %v; want 413", resp, err)
	}
	resp, err = p.dialer.Call(context.Background(), &conduitv1.RpcRequest{Path: "/x"})
	if err != nil || resp.GetStatus() != 200 {
		t.Fatalf("session did not survive: %v, %v", resp, err)
	}
}

// blockingCloseConn is a transport whose Close blocks until released, as
// a ws Close does while a writer is stuck.
type blockingCloseConn struct {
	transport.Conn
	release chan struct{}
	once    sync.Once
}

func (c *blockingCloseConn) Close() error {
	<-c.release
	var err error
	c.once.Do(func() { err = c.Conn.Close() })
	return err
}

// TestFailDoesNotWaitForTransportClose: streams fail as soon as the
// session ends, even if closing the transport blocks (1a-r1-F10).
func TestFailDoesNotWaitForTransportClose(t *testing.T) {
	a, b := transport.Pipe(transport.MemoryOptions{Buffer: 64})
	conn := &blockingCloseConn{Conn: a, release: make(chan struct{})}
	defer close(conn.release)
	raw := &rawPeer{t: t, conn: b}
	go func() {
		raw.recv() // hello
		raw.send(&conduitv1.Frame{Body: &conduitv1.Frame_Welcome{Welcome: &conduitv1.Welcome{SessionId: "raw"}}})
	}()
	s, _, err := Dial(context.Background(), transport.DialerFunc(func(context.Context) (transport.Conn, error) { return conn, nil }), Config{}, testHello())
	if err != nil {
		t.Fatal(err)
	}
	res := make(chan Stream, 1)
	go func() {
		st, err := s.OpenStream(context.Background(), tcpOpen())
		if err != nil {
			t.Error(err)
		}
		res <- st
	}()
	o := raw.recvType("stream_open").GetStreamOpen()
	raw.send(&conduitv1.Frame{Body: &conduitv1.Frame_StreamAccept{StreamAccept: &conduitv1.StreamAccept{StreamId: o.GetStreamId(), InitialWindow: DefaultStreamWindow}}})
	st := <-res

	go func() { _ = s.Close() }()
	readErr := make(chan error, 1)
	go func() {
		_, err := st.Read(make([]byte, 1))
		readErr <- err
	}()
	select {
	case err := <-readErr:
		if !errors.Is(err, ErrSessionClosed) {
			t.Fatalf("read err = %v, want ErrSessionClosed", err)
		}
	case <-time.After(waitTimeout):
		t.Fatal("stream read blocked behind the transport close")
	}
}

// TestAbortReplacesPurgedGracefulClose: a graceful StreamClose still
// queued behind data when the stream is aborted is replaced by an
// abortive one, so the peer always learns the stream ended (1a-r1-F11).
func TestAbortReplacesPurgedGracefulClose(t *testing.T) {
	s, raw := dialAgainstRaw(t, Config{}, transport.MemoryOptions{Buffer: 0})
	res := make(chan Stream, 1)
	go func() {
		st, err := s.OpenStream(context.Background(), tcpOpen())
		if err != nil {
			t.Error(err)
		}
		res <- st
	}()
	o := raw.recvType("stream_open").GetStreamOpen()
	id := o.GetStreamId()
	raw.send(&conduitv1.Frame{Body: &conduitv1.Frame_StreamAccept{StreamAccept: &conduitv1.StreamAccept{StreamId: id, InitialWindow: 3 * MaxDataFrame}}})
	st := <-res
	// The writer blocks on the first data frame (the raw peer is not
	// reading); the rest and the graceful close stay queued.
	if _, err := st.Write(make([]byte, 3*MaxDataFrame)); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	eventually(t, "close queued", func() bool { return s.Stats().QueuedDataBytes > 2*MaxDataFrame })

	// The peer overruns the stream window: the stream is aborted with 4400.
	for i := 0; i <= DefaultStreamWindow/MaxDataFrame; i++ {
		raw.send(&conduitv1.Frame{Body: &conduitv1.Frame_StreamData{StreamData: &conduitv1.StreamData{StreamId: id, Data: make([]byte, MaxDataFrame)}}})
	}
	eventually(t, "stream removed", func() bool { return s.Stats().OpenStreams == 0 })
	for {
		f := raw.recv()
		switch FrameType(f) {
		case "stream_data", "stream_window", "ping", "pong":
			continue
		case "stream_close":
			if c := f.GetStreamClose(); c.GetStreamId() != id || c.GetCode() != CloseProtocolError {
				t.Fatalf("stream close = %v, want %d/4400", c, id)
			}
			return
		default:
			t.Fatalf("unexpected %s", FrameType(f))
		}
	}
}
