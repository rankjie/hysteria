package trafficlogger

import (
	"cmp"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/apernet/hysteria/core/v2/server"
)

const (
	indexHTML = `<!DOCTYPE html><html lang="en"><head> <meta charset="UTF-8"> <meta name="viewport" content="width=device-width, initial-scale=1.0"> <title>Hysteria Traffic Stats API Server</title> <style>body{font-family: Arial, sans-serif; display: flex; justify-content: center; align-items: center; height: 100vh; margin: 0; padding: 0; background-color: #f4f4f4;}.container{padding: 20px; background-color: #fff; box-shadow: 0 4px 6px rgba(0, 0, 0, 0.1); border-radius: 5px;}</style></head><body> <div class="container"> <p>This is a Hysteria Traffic Stats API server.</p><p>Check the documentation for usage.</p></div></body></html>`

	statsShardCount  = 64
	streamShardCount = 64
)

// TrafficStatsServer implements both server.TrafficLogger and http.Handler
// to provide a simple HTTP API to get the traffic stats per user.
type TrafficStatsServer interface {
	server.TrafficLogger
	http.Handler
	AccessRecorder
	SetAuthReloader(AuthReloader)
	SetTLSReloader(TLSReloader)
}

// AccessRecorder keeps per-connection events for GET /access, so consumers do
// not have to parse debug logs to learn who connected to what.
type AccessRecorder interface {
	RecordConnect(addr net.Addr, id string)
	RecordTCP(addr net.Addr, id, reqAddr string, upload, download uint64)
}

// accessRecordLimit bounds memory while no consumer drains /access. Records
// past the limit are counted in "dropped" instead of kept.
const accessRecordLimit = 100000

type AccessRecord struct {
	Time     int64  `json:"time"` // Unix milliseconds
	Kind     string `json:"kind"` // "connect" or "tcp"
	Addr     string `json:"addr"`
	ID       string `json:"id"`
	ReqAddr  string `json:"reqAddr,omitempty"`
	Upload   uint64 `json:"upload"`
	Download uint64 `json:"download"`
}

type AuthReloader interface {
	Reload() (int, error)
}

type TLSReloadResult struct {
	FingerprintSHA256 string    `json:"fingerprintSha256"`
	NotBefore         time.Time `json:"notBefore"`
	NotAfter          time.Time `json:"notAfter"`
}

type TLSReloader interface {
	ReloadTLS() (TLSReloadResult, error)
}

func NewTrafficStatsServer(secret string) TrafficStatsServer {
	s := &trafficStatsServerImpl{
		OnlineMap:     make(map[string]int),
		ConnectionMap: make(map[string]map[*trackedConnection]struct{}),
		Secret:        secret,
	}
	for i := range s.statsShards {
		s.statsShards[i].m = make(map[string]*atomicTrafficStatsEntry)
	}
	for i := range s.streamShards {
		s.streamShards[i].m = make(map[server.HyStream]*server.StreamStats)
	}
	return s
}

var (
	_ server.TrafficLogger                  = (*trafficStatsServerImpl)(nil)
	_ server.TrafficLoggerConnectionTracker = (*trafficStatsServerImpl)(nil)
	_ server.TrafficLoggerCounter           = (*trafficStatsServerImpl)(nil)
)

type statsShard struct {
	mu sync.RWMutex
	m  map[string]*atomicTrafficStatsEntry
	_  [64 - 32]byte // reduce false sharing across adjacent shards
}

type streamShard struct {
	mu sync.RWMutex
	m  map[server.HyStream]*server.StreamStats
	_  [64 - 32]byte
}

type atomicTrafficStatsEntry struct {
	tx     atomic.Uint64
	rx     atomic.Uint64
	active atomic.Bool
	refs   atomic.Int64
}

func (e *atomicTrafficStatsEntry) Add(tx, rx uint64) bool {
	if tx > 0 {
		e.tx.Add(tx)
	}
	if rx > 0 {
		e.rx.Add(rx)
	}
	if !e.active.Load() {
		e.active.Store(true)
	}
	return true
}

type trafficStatsServerImpl struct {
	statsShards  [statsShardCount]statsShard
	streamShards [streamShardCount]streamShard

	onlineMu  sync.RWMutex
	OnlineMap map[string]int

	connMu        sync.Mutex
	ConnectionMap map[string]map[*trackedConnection]struct{}

	Secret       string
	authReloader atomic.Pointer[AuthReloader]
	tlsReloader  atomic.Pointer[TLSReloader]

	accessMutex   sync.Mutex
	accessRecords []AccessRecord
	accessDropped uint64
}

type trafficStatsEntry struct {
	Tx uint64 `json:"tx"`
	Rx uint64 `json:"rx"`
}

type trackedConnection struct {
	disconnect func()
}

func hashString(s string) uint64 {
	var h uint64 = 14695981039346656037
	for i := 0; i < len(s); i++ {
		h ^= uint64(s[i])
		h *= 1099511628211
	}
	return h
}

func streamShardIndex(stream server.HyStream) int {
	v := reflect.ValueOf(stream)
	if v.Kind() == reflect.Pointer {
		p := uint64(v.Pointer())
		return int((p ^ (p >> 12)) & (streamShardCount - 1))
	}
	return int(uint64(stream.StreamID()) & (streamShardCount - 1))
}

func (s *trafficStatsServerImpl) SetAuthReloader(reloader AuthReloader) {
	if reloader == nil {
		s.authReloader.Store(nil)
		return
	}
	s.authReloader.Store(&reloader)
}

func (s *trafficStatsServerImpl) SetTLSReloader(reloader TLSReloader) {
	if reloader == nil {
		s.tlsReloader.Store(nil)
		return
	}
	s.tlsReloader.Store(&reloader)
}

func (s *trafficStatsServerImpl) statsShardFor(id string) *statsShard {
	return &s.statsShards[hashString(id)&(statsShardCount-1)]
}

func (s *trafficStatsServerImpl) AcquireTrafficCounter(id string) (server.TrafficCounter, func()) {
	shard := s.statsShardFor(id)
	shard.mu.RLock()
	entry := shard.m[id]
	if entry != nil {
		entry.refs.Add(1)
		shard.mu.RUnlock()
		return entry, sync.OnceFunc(func() {
			entry.refs.Add(-1)
		})
	}
	shard.mu.RUnlock()

	shard.mu.Lock()
	entry = shard.m[id]
	if entry == nil {
		entry = &atomicTrafficStatsEntry{}
		shard.m[id] = entry
	}
	entry.refs.Add(1)
	shard.mu.Unlock()
	return entry, sync.OnceFunc(func() {
		entry.refs.Add(-1)
	})
}

func (s *trafficStatsServerImpl) LogTraffic(id string, tx, rx uint64) (ok bool) {
	shard := s.statsShardFor(id)
	shard.mu.RLock()
	entry := shard.m[id]
	if entry != nil {
		entry.Add(tx, rx)
		shard.mu.RUnlock()
		return true
	}
	shard.mu.RUnlock()

	shard.mu.Lock()
	entry = shard.m[id]
	if entry == nil {
		entry = &atomicTrafficStatsEntry{}
		shard.m[id] = entry
	}
	entry.Add(tx, rx)
	shard.mu.Unlock()
	return true
}

func (s *trafficStatsServerImpl) TrackConnection(id string, disconnect func()) func() {
	connection := &trackedConnection{disconnect: disconnect}
	s.connMu.Lock()
	connections := s.ConnectionMap[id]
	if connections == nil {
		connections = make(map[*trackedConnection]struct{})
		s.ConnectionMap[id] = connections
	}
	connections[connection] = struct{}{}
	s.connMu.Unlock()

	return sync.OnceFunc(func() {
		s.connMu.Lock()
		defer s.connMu.Unlock()
		connections := s.ConnectionMap[id]
		delete(connections, connection)
		if len(connections) == 0 {
			delete(s.ConnectionMap, id)
		}
	})
}

// LogOnlineState updates the online state to the online map.
func (s *trafficStatsServerImpl) LogOnlineState(id string, online bool) {
	s.onlineMu.Lock()
	defer s.onlineMu.Unlock()

	if online {
		s.OnlineMap[id]++
	} else {
		s.OnlineMap[id]--
		if s.OnlineMap[id] <= 0 {
			delete(s.OnlineMap, id)
		}
	}
}

func (s *trafficStatsServerImpl) TraceStream(stream server.HyStream, stats *server.StreamStats) {
	shard := &s.streamShards[streamShardIndex(stream)]
	shard.mu.Lock()
	shard.m[stream] = stats
	shard.mu.Unlock()
}

func (s *trafficStatsServerImpl) UntraceStream(stream server.HyStream) {
	shard := &s.streamShards[streamShardIndex(stream)]
	shard.mu.Lock()
	delete(shard.m, stream)
	shard.mu.Unlock()
}

func (s *trafficStatsServerImpl) RecordConnect(addr net.Addr, id string) {
	s.appendAccess(AccessRecord{Kind: "connect", Addr: addr.String(), ID: id})
}

func (s *trafficStatsServerImpl) RecordTCP(addr net.Addr, id, reqAddr string, upload, download uint64) {
	s.appendAccess(AccessRecord{Kind: "tcp", Addr: addr.String(), ID: id, ReqAddr: reqAddr, Upload: upload, Download: download})
}

func (s *trafficStatsServerImpl) appendAccess(record AccessRecord) {
	record.Time = time.Now().UnixMilli()
	s.accessMutex.Lock()
	defer s.accessMutex.Unlock()
	if len(s.accessRecords) >= accessRecordLimit {
		s.accessDropped++
		return
	}
	s.accessRecords = append(s.accessRecords, record)
}

func (s *trafficStatsServerImpl) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if s.Secret != "" && r.Header.Get("Authorization") != s.Secret {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if r.Method == http.MethodGet && r.URL.Path == "/" {
		_, _ = w.Write([]byte(indexHTML))
		return
	}
	if r.Method == http.MethodGet && r.URL.Path == "/traffic" {
		s.getTraffic(w, r)
		return
	}
	if r.Method == http.MethodPost && r.URL.Path == "/kick" {
		s.kick(w, r)
		return
	}
	if r.Method == http.MethodGet && r.URL.Path == "/online" {
		s.getOnline(w, r)
		return
	}
	if r.Method == http.MethodGet && r.URL.Path == "/access" {
		s.getAccess(w, r)
		return
	}
	if r.Method == http.MethodGet && r.URL.Path == "/dump/streams" {
		s.getDumpStreams(w, r)
		return
	}
	if r.Method == http.MethodPost && r.URL.Path == "/auth/reload" {
		s.reloadAuth(w)
		return
	}
	if r.Method == http.MethodPost && r.URL.Path == "/tls/reload" {
		s.reloadTLS(w)
		return
	}
	http.NotFound(w, r)
}

func (s *trafficStatsServerImpl) reloadTLS(w http.ResponseWriter) {
	rp := s.tlsReloader.Load()
	if rp == nil || *rp == nil {
		http.Error(w, "local TLS certificate is not configured", http.StatusNotFound)
		return
	}
	result, err := (*rp).ReloadTLS()
	if err != nil {
		http.Error(w, "failed to reload TLS certificate", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(result)
}

func (s *trafficStatsServerImpl) reloadAuth(w http.ResponseWriter) {
	rp := s.authReloader.Load()
	if rp == nil || *rp == nil {
		http.Error(w, "file authentication is not configured", http.StatusNotFound)
		return
	}
	count, err := (*rp).Reload()
	if err != nil {
		http.Error(w, "failed to reload authentication snapshot", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(struct {
		Users int `json:"users"`
	}{Users: count})
}

func (s *trafficStatsServerImpl) getTraffic(w http.ResponseWriter, r *http.Request) {
	bClear, _ := strconv.ParseBool(r.URL.Query().Get("clear"))
	snapshot := make(map[string]trafficStatsEntry)
	var pruneIDs []string
	for i := range s.statsShards {
		shard := &s.statsShards[i]
		pruneIDs = pruneIDs[:0]
		shard.mu.RLock()
		for id, entry := range shard.m {
			var tx, rx uint64
			var active bool
			if bClear {
				active = entry.active.Swap(false)
				tx = entry.tx.Swap(0)
				rx = entry.rx.Swap(0)
				if !active && tx == 0 && rx == 0 && entry.refs.Load() == 0 {
					pruneIDs = append(pruneIDs, id)
				}
			} else {
				tx = entry.tx.Load()
				rx = entry.rx.Load()
				active = entry.active.Load()
			}
			if active || tx > 0 || rx > 0 {
				snapshot[id] = trafficStatsEntry{Tx: tx, Rx: rx}
			}
		}
		shard.mu.RUnlock()
		if len(pruneIDs) > 0 {
			shard.mu.Lock()
			for _, id := range pruneIDs {
				if entry, ok := shard.m[id]; ok && entry.refs.Load() == 0 && !entry.active.Load() && entry.tx.Load() == 0 && entry.rx.Load() == 0 {
					delete(shard.m, id)
				}
			}
			shard.mu.Unlock()
		}
	}
	jb, err := json.Marshal(snapshot)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_, _ = w.Write(jb)
}

func (s *trafficStatsServerImpl) getAccess(w http.ResponseWriter, r *http.Request) {
	bClear, _ := strconv.ParseBool(r.URL.Query().Get("clear"))
	s.accessMutex.Lock()
	records, dropped := s.accessRecords, s.accessDropped
	if bClear {
		s.accessRecords, s.accessDropped = nil, 0
	} else {
		records = slices.Clone(records)
	}
	s.accessMutex.Unlock()
	if records == nil {
		records = []AccessRecord{}
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	err := json.NewEncoder(w).Encode(struct {
		Records []AccessRecord `json:"records"`
		Dropped uint64         `json:"dropped"`
	}{records, dropped})
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

func (s *trafficStatsServerImpl) getOnline(w http.ResponseWriter, r *http.Request) {
	s.onlineMu.RLock()
	jb, err := json.Marshal(s.OnlineMap)
	s.onlineMu.RUnlock()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_, _ = w.Write(jb)
}

type dumpStreamEntry struct {
	State string `json:"state"`

	Auth       string `json:"auth"`
	Connection uint32 `json:"connection"`
	Stream     uint64 `json:"stream"`

	ReqAddr       string `json:"req_addr"`
	HookedReqAddr string `json:"hooked_req_addr"`

	Tx uint64 `json:"tx"`
	Rx uint64 `json:"rx"`

	InitialAt    string `json:"initial_at"`
	LastActiveAt string `json:"last_active_at"`

	// for text/plain output
	initialTime    time.Time
	lastActiveTime time.Time
}

func (e *dumpStreamEntry) fromStreamStats(stream server.HyStream, s *server.StreamStats) {
	e.State = s.State.Load().String()
	e.Auth = s.AuthID
	e.Connection = s.ConnID
	e.Stream = uint64(stream.StreamID())
	e.ReqAddr = s.ReqAddr.Load()
	e.HookedReqAddr = s.HookedReqAddr.Load()
	e.Tx = s.Tx.Load()
	e.Rx = s.Rx.Load()
	e.initialTime = s.InitialTime
	e.lastActiveTime = s.LastActiveTime.Load()
	e.InitialAt = e.initialTime.Format(time.RFC3339Nano)
	e.LastActiveAt = e.lastActiveTime.Format(time.RFC3339Nano)
}

func formatDumpStreamLine(state, auth, connection, stream, reqAddr, hookedReqAddr, tx, rx, lifetime, lastActive string) string {
	return fmt.Sprintf("%-8s %-12s %12s %8s %12s %12s %12s %12s %-16s %s", state, auth, connection, stream, tx, rx, lifetime, lastActive, reqAddr, hookedReqAddr)
}

func (e *dumpStreamEntry) String() string {
	stateText := strings.ToUpper(e.State)
	connectionText := fmt.Sprintf("%08X", e.Connection)
	streamText := strconv.FormatUint(e.Stream, 10)
	reqAddrText := e.ReqAddr
	if reqAddrText == "" {
		reqAddrText = "-"
	}
	hookedReqAddrText := e.HookedReqAddr
	if hookedReqAddrText == "" {
		hookedReqAddrText = "-"
	}
	txText := strconv.FormatUint(e.Tx, 10)
	rxText := strconv.FormatUint(e.Rx, 10)
	lifetime := time.Since(e.initialTime)
	if lifetime < 10*time.Minute {
		lifetime = lifetime.Round(time.Millisecond)
	} else {
		lifetime = lifetime.Round(time.Second)
	}
	lastActive := time.Since(e.lastActiveTime)
	if lastActive < 10*time.Minute {
		lastActive = lastActive.Round(time.Millisecond)
	} else {
		lastActive = lastActive.Round(time.Second)
	}

	return formatDumpStreamLine(stateText, e.Auth, connectionText, streamText, reqAddrText, hookedReqAddrText, txText, rxText, lifetime.String(), lastActive.String())
}

func (s *trafficStatsServerImpl) getDumpStreams(w http.ResponseWriter, r *http.Request) {
	entries := make([]dumpStreamEntry, 0, 64)
	for i := range s.streamShards {
		shard := &s.streamShards[i]
		shard.mu.RLock()
		for stream, stats := range shard.m {
			var entry dumpStreamEntry
			entry.fromStreamStats(stream, stats)
			entries = append(entries, entry)
		}
		shard.mu.RUnlock()
	}

	slices.SortFunc(entries, func(lhs, rhs dumpStreamEntry) int {
		if ret := cmp.Compare(lhs.Auth, rhs.Auth); ret != 0 {
			return ret
		}
		if ret := cmp.Compare(lhs.Connection, rhs.Connection); ret != 0 {
			return ret
		}
		if ret := cmp.Compare(lhs.Stream, rhs.Stream); ret != 0 {
			return ret
		}
		return 0
	})

	accept := r.Header.Get("Accept")

	if strings.Contains(accept, "text/plain") {
		// Generate netstat-like output for humans
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")

		// Print table header
		_, _ = fmt.Fprintln(w, formatDumpStreamLine("State", "Auth", "Connection", "Stream", "Req-Addr", "Hooked-Req-Addr", "TX-Bytes", "RX-Bytes", "Lifetime", "Last-Active"))
		for _, entry := range entries {
			_, _ = fmt.Fprintln(w, entry.String())
		}
		return
	}

	// Response with json by default
	wrapper := struct {
		Streams []dumpStreamEntry `json:"streams"`
	}{entries}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	err := json.NewEncoder(w).Encode(&wrapper)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

func (s *trafficStatsServerImpl) kick(w http.ResponseWriter, r *http.Request) {
	var ids []string
	err := json.NewDecoder(r.Body).Decode(&ids)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var disconnects []func()
	s.connMu.Lock()
	for _, id := range ids {
		for connection := range s.ConnectionMap[id] {
			disconnects = append(disconnects, connection.disconnect)
		}
		delete(s.ConnectionMap, id)
	}
	s.connMu.Unlock()
	for _, disconnect := range disconnects {
		disconnect()
	}

	w.WriteHeader(http.StatusOK)
}
