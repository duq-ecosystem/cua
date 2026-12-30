package browser

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/cdproto/runtime"
	"github.com/chromedp/chromedp"
)

const (
	defaultSettleTimeoutMs = 1500
	maxSettleTimeoutMs     = 15000
	maxQuietWindowMs       = 100
)

type settleTracker struct {
	mu       sync.Mutex
	inflight map[network.RequestID]struct{}
	loaded   bool
	notify   chan struct{}
}

func newSettleTracker() *settleTracker {
	return &settleTracker{
		inflight: make(map[network.RequestID]struct{}),
		loaded:   true,
		notify:   make(chan struct{}, 1),
	}
}

func (s *settleTracker) signal() {
	select {
	case s.notify <- struct{}{}:
	default:
	}
}

func (s *settleTracker) onEvent(ev any) {
	s.mu.Lock()
	switch e := ev.(type) {
	case *network.EventRequestWillBeSent:
		s.inflight[e.RequestID] = struct{}{}
	case *network.EventLoadingFinished:
		delete(s.inflight, e.RequestID)
	case *network.EventLoadingFailed:
		delete(s.inflight, e.RequestID)
	case *page.EventFrameNavigated:
		if e.Frame != nil && e.Frame.ParentID == "" {
			clear(s.inflight)
			s.loaded = false
		}
	case *page.EventLoadEventFired:
		s.loaded = true
	case *page.EventLifecycleEvent:
		if e.Name == "load" || e.Name == "networkIdle" {
			s.loaded = true
		}
	default:
		s.mu.Unlock()
		return
	}
	s.mu.Unlock()
	s.signal()
}

func (s *settleTracker) isQuiet() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loaded && len(s.inflight) == 0
}

func waitSettle(opCtx context.Context, timeoutMs int) error {
	if timeoutMs <= 0 {
		timeoutMs = defaultSettleTimeoutMs
	}
	if timeoutMs > maxSettleTimeoutMs {
		timeoutMs = maxSettleTimeoutMs
	}

	budget := time.Duration(timeoutMs) * time.Millisecond
	budgetCtx, cancel := context.WithTimeout(opCtx, budget)
	defer cancel()

	// Enable lifecycle and network notifications; ignore non-cancellation errors
	// on targets that already have them enabled or do not support them.
	if _, err := chromedp.Call(budgetCtx, page.SetLifecycleEventsEnabled, page.SetLifecycleEventsEnabledParams{Enabled: true}); err != nil {
		if opCtx.Err() != nil {
			return opCtx.Err()
		}
		if budgetCtx.Err() != nil {
			return nil
		}
	}
	if _, err := chromedp.Call(budgetCtx, network.Enable, network.EnableParams{}); err != nil {
		if opCtx.Err() != nil {
			return opCtx.Err()
		}
		if budgetCtx.Err() != nil {
			return nil
		}
	}

	tracker := newSettleTracker()
	listenCtx, listenCancel := context.WithCancel(budgetCtx)
	defer listenCancel()

	if err := chromedp.Listen(listenCtx, tracker.onEvent); err != nil {
		if opCtx.Err() != nil {
			return opCtx.Err()
		}
		if budgetCtx.Err() != nil {
			return nil
		}
		return err
	}

	quietMs := min(maxQuietWindowMs, timeoutMs/4)
	if quietMs < 1 {
		quietMs = 1
	}

	js := fmt.Sprintf(`new Promise(function(resolve) {
  var settled = false;
  var timer = null;
  var maxTimer = null;
  var observer = null;
  var finish = function() {
    if (settled) return;
    settled = true;
    if (timer !== null) clearTimeout(timer);
    if (maxTimer !== null) clearTimeout(maxTimer);
    if (observer) observer.disconnect();
    if (document.hidden) {
      setTimeout(function() { resolve(true); }, 0);
    } else {
      requestAnimationFrame(function() { resolve(true); });
    }
  };
  maxTimer = setTimeout(finish, %d);
  var schedule = function() {
    if (settled) return;
    if (timer !== null) clearTimeout(timer);
    timer = setTimeout(finish, %d);
  };
  var startObserver = function() {
    var target = document.documentElement || document;
    if (target && typeof MutationObserver !== 'undefined') {
      observer = new MutationObserver(schedule);
      observer.observe(target, {
        subtree: true,
        childList: true,
        attributes: true,
        characterData: true
      });
    }
    schedule();
  };
  if (document.readyState === 'complete') {
    startObserver();
  } else {
    window.addEventListener('load', startObserver, { once: true });
  }
})`, timeoutMs, quietMs)

	evalRes, evalErr := chromedp.Call(budgetCtx, runtime.Evaluate, runtime.EvaluateParams{
		Expression:    js,
		AwaitPromise:  boolPtr(true),
		ReturnByValue: boolPtr(true),
	})
	if opCtx.Err() != nil {
		return opCtx.Err()
	}
	if budgetCtx.Err() != nil {
		return nil
	}
	if evalErr == nil && evalRes.ExceptionDetails == nil && tracker.isQuiet() {
		return nil
	}

	// If navigation destroyed the JS execution context mid-wait or network
	// requests are still in flight, wait event-driven on CDP lifecycle & network quiet.
	return waitNetworkAndLifecycleQuiet(opCtx, budgetCtx, tracker, time.Duration(quietMs)*time.Millisecond)
}

func waitNetworkAndLifecycleQuiet(opCtx, budgetCtx context.Context, tracker *settleTracker, quietWindow time.Duration) error {
	timer := time.NewTimer(quietWindow)
	defer timer.Stop()

	if !tracker.isQuiet() {
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
	}

	for {
		select {
		case <-budgetCtx.Done():
			if opCtx.Err() != nil {
				return opCtx.Err()
			}
			return nil
		case <-timer.C:
			if tracker.isQuiet() {
				return nil
			}
		case <-tracker.notify:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			if tracker.isQuiet() {
				timer.Reset(quietWindow)
			}
		}
	}
}
