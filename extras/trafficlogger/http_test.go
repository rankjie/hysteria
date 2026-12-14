package trafficlogger

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apernet/hysteria/core/v2/server"
)

type authReloaderFunc func() (int, error)

func (f authReloaderFunc) Reload() (int, error) {
	return f()
}

func newConnectionTrackingStats(t *testing.T) (TrafficStatsServer, server.TrafficLoggerConnectionTracker) {
	t.Helper()
	stats := NewTrafficStatsServer("")
	tracker, ok := stats.(server.TrafficLoggerConnectionTracker)
	if !ok {
		t.Fatal("built-in traffic stats server does not support connection tracking")
	}
	return stats, tracker
}

func kickAuthIDs(stats TrafficStatsServer, body string) int {
	req := httptest.NewRequest(http.MethodPost, "/kick", strings.NewReader(body))
	recorder := httptest.NewRecorder()
	stats.ServeHTTP(recorder, req)
	return recorder.Code
}

func TestKickDisconnectsAllConcurrentConnectionsForAuthID(t *testing.T) {
	const authID = "shared-user"
	stats, tracker := newConnectionTrackingStats(t)
	var sharedDisconnects atomic.Int32
	var otherDisconnects atomic.Int32
	untrackFirst := tracker.TrackConnection(authID, func() { sharedDisconnects.Add(1) })
	untrackSecond := tracker.TrackConnection(authID, func() { sharedDisconnects.Add(1) })
	untrackOther := tracker.TrackConnection("other-user", func() { otherDisconnects.Add(1) })
	defer untrackFirst()
	defer untrackSecond()
	defer untrackOther()

	if status := kickAuthIDs(stats, `["shared-user"]`); status != http.StatusOK {
		t.Fatalf("kick status = %d, want %d", status, http.StatusOK)
	}
	if got := sharedDisconnects.Load(); got != 2 {
		t.Fatalf("kick disconnected %d of 2 active connections", got)
	}
	if got := otherDisconnects.Load(); got != 0 {
		t.Fatalf("kick disconnected %d connections for a different auth ID", got)
	}

	if status := kickAuthIDs(stats, `["shared-user"]`); status != http.StatusOK {
		t.Fatalf("repeated kick status = %d, want %d", status, http.StatusOK)
	}
	if got := sharedDisconnects.Load(); got != 2 {
		t.Fatalf("repeated kick called disconnect callbacks %d times, want 2", got)
	}
}

func TestAuthReloadEndpointIsAuthenticatedAndReturnsUserCount(t *testing.T) {
	stats := NewTrafficStatsServer("secret")
	var calls atomic.Int32
	stats.SetAuthReloader(authReloaderFunc(func() (int, error) {
		calls.Add(1)
		return 22052, nil
	}))

	unauthorizedRequest := httptest.NewRequest(http.MethodPost, "/auth/reload", nil)
	unauthorizedRecorder := httptest.NewRecorder()
	stats.ServeHTTP(unauthorizedRecorder, unauthorizedRequest)
	if unauthorizedRecorder.Code != http.StatusUnauthorized {
		t.Fatalf("unauthorized status = %d, want %d", unauthorizedRecorder.Code, http.StatusUnauthorized)
	}
	if calls.Load() != 0 {
		t.Fatal("unauthorized request reloaded authentication")
	}

	request := httptest.NewRequest(http.MethodPost, "/auth/reload", nil)
	request.Header.Set("Authorization", "secret")
	recorder := httptest.NewRecorder()
	stats.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("reload status = %d, want %d", recorder.Code, http.StatusOK)
	}
	var response struct {
		Users int `json:"users"`
	}
	if err := json.NewDecoder(recorder.Body).Decode(&response); err != nil {
		t.Fatal(err)
	}
	if response.Users != 22052 {
		t.Fatalf("reload users = %d, want 22052", response.Users)
	}
}

func TestAuthReloadEndpointKeepsReloadFailureOpaque(t *testing.T) {
	stats := NewTrafficStatsServer("")
	stats.SetAuthReloader(authReloaderFunc(func() (int, error) {
		return 0, errors.New("sensitive path detail")
	}))
	request := httptest.NewRequest(http.MethodPost, "/auth/reload", nil)
	recorder := httptest.NewRecorder()

	stats.ServeHTTP(recorder, request)

	if recorder.Code != http.StatusInternalServerError {
		t.Fatalf("reload status = %d, want %d", recorder.Code, http.StatusInternalServerError)
	}
	if strings.Contains(recorder.Body.String(), "sensitive path detail") {
		t.Fatal("reload response exposed the underlying error")
	}
}

func TestUntrackedConnectionIsNotKicked(t *testing.T) {
	stats, tracker := newConnectionTrackingStats(t)
	var disconnects atomic.Int32
	untrack := tracker.TrackConnection("former-user", func() { disconnects.Add(1) })
	untrack()
	untrack()

	if status := kickAuthIDs(stats, `["former-user"]`); status != http.StatusOK {
		t.Fatalf("kick status = %d, want %d", status, http.StatusOK)
	}
	if got := disconnects.Load(); got != 0 {
		t.Fatalf("kick disconnected an untracked connection %d times", got)
	}
}

func TestKickRunsDisconnectCallbacksOutsideTrackerLock(t *testing.T) {
	const authID = "shared-user"
	stats, tracker := newConnectionTrackingStats(t)
	disconnectStarted := make(chan struct{})
	releaseDisconnect := make(chan struct{})
	tracker.TrackConnection(authID, func() {
		close(disconnectStarted)
		<-releaseDisconnect
	})

	kickDone := make(chan int, 1)
	go func() {
		kickDone <- kickAuthIDs(stats, `["shared-user"]`)
	}()
	select {
	case <-disconnectStarted:
	case <-time.After(time.Second):
		t.Fatal("kick did not invoke the existing connection callback")
	}

	var replacementDisconnects atomic.Int32
	replacementTracked := make(chan struct{})
	go func() {
		tracker.TrackConnection(authID, func() { replacementDisconnects.Add(1) })
		close(replacementTracked)
	}()
	select {
	case <-replacementTracked:
	case <-time.After(time.Second):
		close(releaseDisconnect)
		<-kickDone
		t.Fatal("tracking a new connection blocked behind a disconnect callback")
	}
	close(releaseDisconnect)

	if status := <-kickDone; status != http.StatusOK {
		t.Fatalf("kick status = %d, want %d", status, http.StatusOK)
	}
	if got := replacementDisconnects.Load(); got != 0 {
		t.Fatalf("kick disconnected %d connections registered after its snapshot", got)
	}
	if status := kickAuthIDs(stats, `["shared-user"]`); status != http.StatusOK {
		t.Fatalf("second kick status = %d, want %d", status, http.StatusOK)
	}
	if got := replacementDisconnects.Load(); got != 1 {
		t.Fatalf("second kick disconnected replacement connection %d times, want 1", got)
	}
}

func TestShardedTrafficStatsAccountingAndClear(t *testing.T) {
	stats := NewTrafficStatsServer("secret")
	counterLogger, ok := stats.(server.TrafficLoggerCounter)
	if !ok {
		t.Fatal("TrafficStatsServer does not implement TrafficLoggerCounter")
	}

	const (
		numUsers   = 16
		perGorIter = 2000
		txStep     = 13
		rxStep     = 29
	)

	totals := make(map[string]trafficStatsEntry)
	var pollMu sync.Mutex
	poll := func() {
		req := httptest.NewRequest(http.MethodGet, "/traffic?clear=1", nil)
		req.Header.Set("Authorization", "secret")
		w := httptest.NewRecorder()
		stats.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Errorf("/traffic?clear=1 status = %d", w.Code)
			return
		}
		var snap map[string]trafficStatsEntry
		if err := json.Unmarshal(w.Body.Bytes(), &snap); err != nil {
			t.Errorf("unmarshal /traffic: %v", err)
			return
		}
		pollMu.Lock()
		for id, v := range snap {
			cur := totals[id]
			cur.Tx += v.Tx
			cur.Rx += v.Rx
			totals[id] = cur
		}
		pollMu.Unlock()
	}

	stopPoll := make(chan struct{})
	var pollWG sync.WaitGroup
	pollWG.Add(1)
	go func() {
		defer pollWG.Done()
		for {
			select {
			case <-stopPoll:
				return
			default:
				poll()
				time.Sleep(time.Millisecond)
			}
		}
	}()

	var wg sync.WaitGroup
	for u := range numUsers {
		id := "user-" + strconv.Itoa(u)
		wg.Add(2)
		go func() {
			defer wg.Done()
			c, release := counterLogger.AcquireTrafficCounter(id)
			defer release()
			for range perGorIter {
				c.Add(txStep, rxStep)
			}
		}()
		go func() {
			defer wg.Done()
			for range perGorIter {
				stats.LogTraffic(id, txStep, rxStep)
			}
		}()
	}
	wg.Wait()
	close(stopPoll)
	pollWG.Wait()
	// Final drain + prune pass.
	poll()
	poll()

	wantTx := uint64(2 * perGorIter * txStep)
	wantRx := uint64(2 * perGorIter * rxStep)
	for u := range numUsers {
		id := "user-" + strconv.Itoa(u)
		got := totals[id]
		if got.Tx != wantTx || got.Rx != wantRx {
			t.Fatalf("user %s traffic = %+v, want tx=%d rx=%d", id, got, wantTx, wantRx)
		}
	}

	// After two clears with no active references, map entries should be pruned.
	impl := stats.(*trafficStatsServerImpl)
	remaining := 0
	for i := range impl.statsShards {
		impl.statsShards[i].mu.RLock()
		remaining += len(impl.statsShards[i].m)
		impl.statsShards[i].mu.RUnlock()
	}
	if remaining != 0 {
		t.Fatalf("expected 0 remaining unreferenced stats entries after prune, got %d", remaining)
	}
}

func BenchmarkTrafficStatsLogTrafficParallel(b *testing.B) {
	stats := NewTrafficStatsServer("secret")
	users := make([]string, 64)
	for i := range users {
		users[i] = strconv.Itoa(i + 1)
	}
	var seq atomic.Uint64
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		id := users[seq.Add(1)%uint64(len(users))]
		for pb.Next() {
			stats.LogTraffic(id, 16384, 0)
		}
	})
}

func BenchmarkTrafficStatsAcquireCounterParallel(b *testing.B) {
	stats := NewTrafficStatsServer("secret")
	cl := stats.(server.TrafficLoggerCounter)
	users := make([]string, 64)
	for i := range users {
		users[i] = strconv.Itoa(i + 1)
	}
	var seq atomic.Uint64
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		id := users[seq.Add(1)%uint64(len(users))]
		c, release := cl.AcquireTrafficCounter(id)
		defer release()
		for pb.Next() {
			c.Add(16384, 0)
		}
	})
}
