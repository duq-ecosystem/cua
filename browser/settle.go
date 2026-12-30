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

func enableSettleDomains(ctx context.Context) error {
	// Enable lifecycle and network notifications; ignore non-cancellation errors
	// on targets that already have them enabled or do not support them.
	if _, err := chromedp.Call(ctx, page.SetLifecycleEventsEnabled, page.SetLifecycleEventsEnabledParams{Enabled: true}); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	if _, err := chromedp.Call(ctx, network.Enable, network.EnableParams{}); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	return nil
}

func waitSettle(opCtx context.Context, timeoutMs int, tracker *settleTracker) error {
	if timeoutMs <= 0 {
		timeoutMs = defaultSettleTimeoutMs
	}
	if timeoutMs > maxSettleTimeoutMs {
		timeoutMs = maxSettleTimeoutMs
	}

	budget := time.Duration(timeoutMs) * time.Millisecond
	budgetCtx, cancel := context.WithTimeout(opCtx, budget)
	defer cancel()

	if tracker == nil {
		if err := enableSettleDomains(budgetCtx); err != nil {
			if opCtx.Err() != nil {
				return opCtx.Err()
			}
			return nil
		}
		tracker = newSettleTracker()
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
	}

	quietMs := min(maxQuietWindowMs, timeoutMs/4)
	if quietMs < 1 {
		quietMs = 1
	}
	quietWindow := time.Duration(quietMs) * time.Millisecond

	for {
		if opCtx.Err() != nil {
			return opCtx.Err()
		}
		if budgetCtx.Err() != nil {
			return nil
		}

		if !tracker.isQuiet() {
			if err := waitNetworkAndLifecycleQuiet(opCtx, budgetCtx, tracker, quietWindow); err != nil {
				return err
			}
			if budgetCtx.Err() != nil {
				return nil
			}
		}

		remMs := remainingBudgetMs(budgetCtx, timeoutMs)
		if remMs <= 0 {
			return nil
		}
		domOK, err := waitDOMQuiet(opCtx, budgetCtx, remMs, quietMs)
		if err != nil {
			return err
		}
		if budgetCtx.Err() != nil {
			return nil
		}
		if domOK && tracker.isQuiet() {
			return nil
		}
		if !domOK {
			// If navigation destroyed the JS execution context mid-wait, wait on CDP lifecycle & network quiet.
			if err := waitNetworkAndLifecycleQuiet(opCtx, budgetCtx, tracker, quietWindow); err != nil {
				return err
			}
			if tracker.isQuiet() {
				return nil
			}
		}
	}
}

func remainingBudgetMs(budgetCtx context.Context, fallbackMs int) int {
	dl, ok := budgetCtx.Deadline()
	if !ok {
		return fallbackMs
	}
	rem := int(time.Until(dl).Milliseconds())
	if rem <= 0 {
		return 0
	}
	return rem
}

func waitDOMQuiet(opCtx, budgetCtx context.Context, timeoutMs, quietMs int) (bool, error) {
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
		return false, opCtx.Err()
	}
	if budgetCtx.Err() != nil {
		return false, nil
	}
	return evalErr == nil && evalRes.ExceptionDetails == nil, nil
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
