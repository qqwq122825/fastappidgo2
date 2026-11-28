package proxyfetch

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestStatusOnlyDoesNotWaitForFinalBody(t *testing.T) {
	release := make(chan struct{})
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "2")
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		select {
		case <-release:
			fmt.Fprint(w, "OK")
		case <-r.Context().Done():
			return
		}
	}))
	defer target.Close()
	defer close(release)
	ep, _ := socksFixture(t, "", target.Listener.Addr().String())
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	// Empty options deliberately default to status-only. The body is never
	// released while Visit executes: waiting for it would hit the deadline.
	status, timing, err := VisitDetailedWithOptions(ctx, ep, target.URL, nil, VisitOptions{})
	if err != nil || status != 200 || timing.HeadersMS <= 0 || timing.BodyReadMS != 0 || timing.BodyBytes != 0 {
		t.Fatalf("status-only waited/read body: status=%d timing=%+v err=%v", status, timing, err)
	}
}

func TestSampleBodyAndLegacyKeepWaitingForBody(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		t.Run(fmt.Sprintf("legacy=%v", legacy), func(t *testing.T) {
			release := make(chan struct{})
			headers := make(chan struct{}, 1)
			target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Length", "2")
				w.WriteHeader(200)
				w.(http.Flusher).Flush()
				headers <- struct{}{}
				select {
				case <-release:
					fmt.Fprint(w, "OK")
				case <-r.Context().Done():
					return
				}
			}))
			defer target.Close()
			ep, _ := socksFixture(t, "", target.Listener.Addr().String())
			type result struct {
				status int
				timing Timing
				err    error
			}
			done := make(chan result, 1)
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			go func() {
				var r result
				if legacy {
					r.status, r.timing, r.err = VisitDetailed(ctx, ep, target.URL, nil)
				} else {
					r.status, r.timing, r.err = VisitDetailedWithOptions(ctx, ep, target.URL, nil, VisitOptions{ResponseMode: SampleBody})
				}
				done <- r
			}()
			select {
			case <-headers:
			case <-time.After(time.Second):
				t.Fatal("fixture did not send headers")
			}
			select {
			case r := <-done:
				t.Fatalf("sample completed before body: %+v", r)
			case <-time.After(25 * time.Millisecond):
			}
			close(release)
			select {
			case r := <-done:
				if r.err != nil || r.status != 200 || r.timing.HeadersMS <= 0 || r.timing.BodyReadMS < 20 || r.timing.BodyBytes != 2 {
					t.Fatalf("sample body result: %+v", r)
				}
			case <-time.After(time.Second):
				t.Fatal("body release did not complete sample")
			}
		})
	}
}

func TestOptionsTruncatedBodyAndHTTPFailure(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/rate" {
			w.Header().Set("Content-Length", "2")
			w.WriteHeader(429)
			fmt.Fprint(w, "NO")
			return
		}
		w.Header().Set("Content-Length", "10")
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		fmt.Fprint(w, "x")
	}))
	defer target.Close()
	ep, _ := socksFixture(t, "", target.Listener.Addr().String())
	for _, mode := range []ResponseMode{StatusOnly, SampleBody} {
		status, timing, err := VisitDetailedWithOptions(context.Background(), ep, target.URL, nil, VisitOptions{ResponseMode: mode})
		if status != 200 || timing.HeadersMS <= 0 {
			t.Fatalf("missing observed HTTP status: %d %+v %v", status, timing, err)
		}
		if mode == StatusOnly {
			if err != nil || timing.BodyReadMS != 0 || timing.BodyBytes != 0 {
				t.Fatalf("status-only should not inspect truncated body: %+v %v", timing, err)
			}
		} else if ErrorCode(err) != "connection_closed" || timing.BodyBytes != 1 || timing.BodyReadMS <= 0 {
			t.Fatalf("sample hid body truncation: %+v %v", timing, err)
		}
		status, timing, err = VisitDetailedWithOptions(context.Background(), ep, target.URL+"/rate", nil, VisitOptions{ResponseMode: mode})
		if status != 429 || ErrorCode(err) != "http_status" || timing.HeadersMS <= 0 {
			t.Fatalf("mode %s hid HTTP429: %d %+v %v", mode, status, timing, err)
		}
		if mode == StatusOnly && (timing.BodyBytes != 0 || timing.BodyReadMS != 0) {
			t.Fatal("status-only HTTP failure read body")
		}
	}
}

func TestOptionsInvalidMode(t *testing.T) {
	_, timing, err := VisitDetailedWithOptions(context.Background(), Endpoint{Host: "127.0.0.1", Port: 1}, "http://example.invalid", nil, VisitOptions{ResponseMode: "unknown"})
	if ErrorCode(err) != "target_options" || timing.TotalMS <= 0 || timing.HeadersMS != 0 || timing.BodyBytes != 0 {
		t.Fatalf("invalid mode: %+v %v", timing, err)
	}
}
