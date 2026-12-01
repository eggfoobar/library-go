package factory

import (
	"context"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/openshift/library-go/pkg/operator/events/eventstesting"
)

type syncRecord struct {
	at       time.Time
	queueKey string
}

// syncRecorder records the time and queue key of every sync() call. Queue keys allow
// distinguishing informer-triggered syncs (custom keys) from resync-triggered syncs
// (DefaultQueueKey).
type syncRecorder struct {
	mu      sync.Mutex
	records []syncRecord
}

func (r *syncRecorder) sync(_ context.Context, controllerContext SyncContext) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.records = append(r.records, syncRecord{at: time.Now(), queueKey: controllerContext.QueueKey()})
	return nil
}

func (r *syncRecorder) countSince(queueKey string, since time.Time) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	count := 0
	for _, record := range r.records {
		if record.queueKey == queueKey && record.at.After(since) {
			count++
		}
	}
	return count
}

func TestAdaptiveResyncIntervalLadder(t *testing.T) {
	cfg := &adaptiveResyncConfig{minInterval: time.Minute, maxInterval: 8 * time.Minute}

	interval := cfg.minInterval
	expected := []time.Duration{2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 8 * time.Minute}
	for i, want := range expected {
		interval = cfg.nextInterval(interval)
		if interval != want {
			t.Errorf("ladder step %d: expected %v, got %v", i, want, interval)
		}
	}
}

// TestAdaptiveResyncBacksOffWithoutEvents verifies that without informer activity the
// resync interval grows geometrically instead of firing at a fixed rate.
func TestAdaptiveResyncBacksOffWithoutEvents(t *testing.T) {
	ctx, cancel := context.WithCancel(context.TODO())
	defer cancel()

	recorder := &syncRecorder{}
	controller := New().
		WithSync(recorder.sync).
		WithAdaptiveResync(50*time.Millisecond, 500*time.Millisecond).
		ToController("AdaptiveBackoffController", eventstesting.NewTestingEventRecorder(t))

	start := time.Now()
	go controller.Run(ctx, 1)

	// With a fixed 50ms resync, ~24 syncs would fire in 1.2s. The adaptive ladder fires
	// at ~50, 150, 350, 750 and 1250ms, so only ~4-5 syncs are expected. Generous bounds
	// tolerate slow CI.
	time.Sleep(1200 * time.Millisecond)

	syncCount := recorder.countSince(DefaultQueueKey, start)
	if syncCount < 3 {
		t.Errorf("expected the adaptive resync to fire at least 3 times, got %d", syncCount)
	}
	if syncCount > 10 {
		t.Errorf("expected the adaptive resync to back off (at most 10 syncs), got %d", syncCount)
	}
}

// TestAdaptiveResyncResetOnInformerEvent verifies that a single informer event resets the
// backoff ladder, so the next resync fires after minInterval instead of the backed-off
// interval.
func TestAdaptiveResyncResetOnInformerEvent(t *testing.T) {
	ctx, cancel := context.WithCancel(context.TODO())
	defer cancel()

	informer := &fakeInformer{}
	recorder := &syncRecorder{}
	controller := New().
		WithSync(recorder.sync).
		WithInformersQueueKeyFunc(func(_ runtime.Object) string { return "obj-key" }, informer).
		WithAdaptiveResync(50*time.Millisecond, 2*time.Second).
		ToController("AdaptiveResetController", eventstesting.NewTestingEventRecorder(t))

	go controller.Run(ctx, 1)

	// Let the resync ladder back off: with no events, resyncs fire at ~50, 150, 350 and
	// 750ms, and the next one is not due until ~1550ms.
	time.Sleep(900 * time.Millisecond)

	// Deliver a single informer event. The event enqueues an immediate sync ("obj-key")
	// and must reset the resync ladder: the next resync ("key") fires within
	// minInterval+jitter (~55ms). Without a reset it would only fire at ~1550ms.
	eventTime := time.Now()
	informer.eventHandler.OnAdd(&corev1.Secret{}, false /* isInInitialList */)

	deadline := eventTime.Add(250 * time.Millisecond)
	for recorder.countSince(DefaultQueueKey, eventTime) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if recorder.countSince(DefaultQueueKey, eventTime) == 0 {
		t.Error("expected a resync within 250ms of the informer event (backoff ladder was not reset)")
	}
}

// TestAdaptiveResyncPostponedWhileInformerActive verifies that while informer events keep
// arriving, the resync timer keeps being pushed out and effectively never fires: the
// safety net is not needed while informers demonstrably deliver events.
func TestAdaptiveResyncPostponedWhileInformerActive(t *testing.T) {
	ctx, cancel := context.WithCancel(context.TODO())
	defer cancel()

	informer := &fakeInformer{}
	recorder := &syncRecorder{}
	controller := New().
		WithSync(recorder.sync).
		WithInformersQueueKeyFunc(func(_ runtime.Object) string { return "obj-key" }, informer).
		WithAdaptiveResync(200*time.Millisecond, 2*time.Second).
		ToController("AdaptiveChurnController", eventstesting.NewTestingEventRecorder(t))

	start := time.Now()
	go controller.Run(ctx, 1)

	// Churn: an event every 50ms for 1s. Every event resets the 200ms resync timer, so
	// (except for a rare timer/signal race, see below) no resync fires during the churn.
	// A fixed 200ms resync would have fired ~5 times.
	for i := 0; i < 20; i++ {
		informer.eventHandler.OnAdd(&corev1.Secret{}, false /* isInInitialList */)
		time.Sleep(50 * time.Millisecond)
	}
	lastEvent := time.Now()

	// The select loop in runAdaptiveResync may occasionally consume an already-fired
	// timer instead of a pending signal, so tolerate a single stray resync.
	if stray := recorder.countSince(DefaultQueueKey, start) - recorder.countSince(DefaultQueueKey, lastEvent); stray > 1 {
		t.Errorf("expected the resync to be postponed while informer events arrive, but it fired %d times", stray)
	}

	// After the churn stops, the tightened safety net must fire within ~minInterval.
	deadline := lastEvent.Add(500 * time.Millisecond)
	for recorder.countSince(DefaultQueueKey, lastEvent) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if recorder.countSince(DefaultQueueKey, lastEvent) == 0 {
		t.Error("expected a resync within 500ms after informer events stopped")
	}
}

func TestWithAdaptiveResyncValidation(t *testing.T) {
	eventRecorder := eventstesting.NewTestingEventRecorder(t)

	newFactory := func() *Factory {
		return New().WithSync(func(_ context.Context, _ SyncContext) error { return nil })
	}

	testCases := []struct {
		name    string
		factory *Factory
	}{
		{
			name:    "combined with ResyncEvery",
			factory: newFactory().ResyncEvery(time.Minute).WithAdaptiveResync(time.Minute, time.Hour),
		},
		{
			name:    "combined with ResyncSchedule",
			factory: newFactory().ResyncSchedule("@hourly").WithAdaptiveResync(time.Minute, time.Hour),
		},
		{
			name:    "zero minimum interval",
			factory: newFactory().WithAdaptiveResync(0, time.Hour),
		},
		{
			name:    "maximum interval below minimum interval",
			factory: newFactory().WithAdaptiveResync(time.Hour, time.Minute),
		},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Errorf("expected ToController() to panic for %q", testCase.name)
				}
			}()
			testCase.factory.ToController("InvalidController", eventRecorder)
		})
	}
}
