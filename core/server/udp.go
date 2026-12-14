package server

import (
	"errors"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"time"

	"github.com/apernet/quic-go"
	"github.com/apernet/quic-go/monotime"

	"github.com/apernet/hysteria/core/v2/internal/frag"
	"github.com/apernet/hysteria/core/v2/internal/protocol"
)

const (
	maxSessionACLCache = 256
)

type udpIO interface {
	ReceiveMessage() (*protocol.UDPMessage, error)
	SendMessage([]byte, *protocol.UDPMessage) error
	Hook(packets [][]byte, reqAddr *string) (bool, error)
	UDP(reqAddr string) (UDPConn, error)
	CheckUDP(reqAddr string) error
}

// udpIOReuse is an optional fast path implemented by udpIOImpl that avoids
// allocating a new protocol.UDPMessage struct per incoming datagram.
type udpIOReuse interface {
	ReceiveMessageInto(dst *protocol.UDPMessage) error
}

type udpEventLogger interface {
	New(sessionID uint32, reqAddr string)
	Close(sessionID uint32, err error, upload, download uint64)
}

type udpSessionEntry struct {
	ID           uint32
	OverrideAddr string // Ignore the address in the UDP message, always use this if not empty
	OriginalAddr string // The original address in the UDP message
	D            *frag.Defragger
	IO           udpIO

	DialFunc func(addr string) (UDPConn, error)
	ExitFunc func(entry *udpSessionEntry, err error, upload, download uint64)

	held        []*protocol.UDPMessage // Messages held back until the hook is done with them
	conn        UDPConn
	connLock    sync.Mutex
	closed      atomic.Bool
	lastActive  atomic.Int64 // monotime.Time nanoseconds
	idleTimeout time.Duration
	idleTimer   *time.Timer

	tx              atomic.Uint64
	rx              atomic.Uint64
	lastAllowedAddr string
	aclCache        map[string]error
}

func newUDPSessionEntry(
	id uint32, io udpIO,
	dialFunc func(string) (UDPConn, error),
	exitFunc func(entry *udpSessionEntry, err error, upload, download uint64),
	idleTimeout time.Duration,
) (e *udpSessionEntry) {
	e = &udpSessionEntry{
		ID:          id,
		D:           &frag.Defragger{},
		IO:          io,
		idleTimeout: idleTimeout,

		DialFunc: dialFunc,
		ExitFunc: exitFunc,
	}
	e.lastActive.Store(int64(monotime.Now()))
	e.idleTimer = time.AfterFunc(idleTimeout, e.onIdleTimer)

	return e
}

func (e *udpSessionEntry) onIdleTimer() {
	if e.closed.Load() {
		return
	}
	elapsed := time.Duration(int64(monotime.Now()) - e.lastActive.Load())
	if elapsed < e.idleTimeout {
		remaining := e.idleTimeout - elapsed
		e.connLock.Lock()
		if !e.closed.Load() {
			e.idleTimer.Reset(remaining)
		}
		e.connLock.Unlock()
		return
	}
	e.CloseWithErr(nil)
}

func (e *udpSessionEntry) touch() bool {
	if e.closed.Load() {
		return false
	}
	e.lastActive.Store(int64(monotime.Now()))
	return true
}

// CloseWithErr closes the session and calls ExitFunc with the given error.
// A nil error indicates the session is cleaned up due to timeout.
func (e *udpSessionEntry) CloseWithErr(err error) {
	// We need this lock to ensure not to create conn after session exit
	e.connLock.Lock()

	if e.closed.Load() {
		// Already closed
		e.connLock.Unlock()
		return
	}

	e.closed.Store(true)
	e.idleTimer.Stop()
	if e.conn != nil {
		_ = e.conn.Close()
	}
	e.connLock.Unlock()

	upload := e.tx.Load()
	download := e.rx.Load()
	e.ExitFunc(e, err, upload, download)
}

// cloneUDPMessage returns an independent copy whose Data slice will not be
// overwritten by subsequent ReceiveMessageInto or Defragger calls.
func cloneUDPMessage(m *protocol.UDPMessage) *protocol.UDPMessage {
	cp := *m
	cp.Data = append([]byte(nil), m.Data...)
	return &cp
}

// Feed feeds a UDP message to the session.
// If the message itself is a complete message, or it completes a fragmented message,
// the message is written to the session's UDP connection, and the number of bytes
// written is returned. Otherwise, 0 and nil are returned.
// Until the connection is established, messages are held back instead, and are
// written together once the hook is done with them.
func (e *udpSessionEntry) Feed(msg *protocol.UDPMessage) (int, error) {
	if !e.touch() {
		return 0, errors.New("session is closed")
	}
	var dfMsg *protocol.UDPMessage
	if msg.FragCount <= 1 {
		dfMsg = msg
	} else {
		// Defragger stores fragment pointers across Feed calls, so when msg is
		// reused by the caller, clone the fragment struct (Data slice already
		// belongs to the received datagram buffer).
		fragCopy := *msg
		dfMsg = e.D.FeedReuse(&fragCopy)
		if dfMsg == nil {
			return 0, nil
		}
	}
	if e.conn != nil {
		return e.write(dfMsg)
	}

	// Session is not established yet; hold an owned copy until the hook finishes.
	e.held = append(e.held, cloneUDPMessage(dfMsg))
	packets := make([][]byte, len(e.held))
	for i, m := range e.held {
		packets[i] = m.Data
	}
	firstAddr := e.held[0].Addr
	addr := firstAddr
	done, err := e.IO.Hook(packets, &addr)
	if err != nil {
		e.CloseWithErr(err)
		return 0, err
	}
	if !done {
		return 0, nil
	}
	if err := e.initConn(firstAddr, addr); err != nil {
		return 0, err
	}
	if e.OverrideAddr == "" {
		e.lastAllowedAddr = firstAddr
		e.aclCache = map[string]error{firstAddr: nil}
	}
	held := e.held
	e.held = nil
	total := 0
	for _, m := range held {
		n, err := e.write(m)
		if err != nil {
			return total, err
		}
		total += n
	}
	return total, nil
}

// write writes a message to the session's UDP connection.
func (e *udpSessionEntry) write(dfMsg *protocol.UDPMessage) (int, error) {
	addr := dfMsg.Addr
	if e.OverrideAddr != "" {
		addr = e.OverrideAddr
	} else if addr != e.lastAllowedAddr {
		if err := e.checkAddr(addr); err != nil {
			return 0, err
		}
	}

	n, err := e.conn.WriteTo(dfMsg.Data, addr)
	if n > 0 {
		e.tx.Add(uint64(n))
	}
	return n, err
}

// checkAddr checks outbound policy for the given address.
// The decision is cached in e.aclCache for future use.
func (e *udpSessionEntry) checkAddr(addr string) error {
	if decision, ok := e.aclCache[addr]; ok {
		if decision == nil {
			e.lastAllowedAddr = addr
		}
		return decision
	}
	decision := e.IO.CheckUDP(addr)
	if len(e.aclCache) >= maxSessionACLCache {
		for k := range e.aclCache {
			delete(e.aclCache, k)
			break
		}
	}
	if e.aclCache == nil {
		e.aclCache = make(map[string]error, 4)
	}
	e.aclCache[addr] = decision
	if decision == nil {
		e.lastAllowedAddr = addr
	}
	return decision
}

// initConn initializes the UDP connection of the session to addr,
// which is what the hook turned the address of the first message into.
// If no error is returned, the e.conn is set to the new connection.
func (e *udpSessionEntry) initConn(firstAddr, addr string) error {
	// We need this lock to ensure not to create conn after session exit
	e.connLock.Lock()

	if e.closed.Load() {
		e.connLock.Unlock()
		return errors.New("session is closed")
	}

	conn, err := e.DialFunc(addr)
	if err != nil {
		// Fail fast if DialFunc failed
		// (usually indicates the connection has been rejected by the ACL)
		e.connLock.Unlock()
		// CloseWithErr acquires the connLock again
		e.CloseWithErr(err)
		return err
	}

	e.conn = conn

	if firstAddr != addr {
		// Hook changed the address, enable address override
		e.OverrideAddr = addr
		e.OriginalAddr = firstAddr
	}
	go e.receiveLoop()

	e.connLock.Unlock()
	return nil
}

// receiveLoop receives incoming UDP packets, packs them into UDP messages,
// and sends using the IO.
// Exit when either the underlying UDP connection returns error (e.g. closed),
// or the IO returns error when sending.
func (e *udpSessionEntry) receiveLoop() {
	udpBuf := make([]byte, protocol.MaxUDPSize)
	msgBuf := make([]byte, protocol.MaxUDPSize)
	// Reused for every packet, SendMessage does not keep it
	var msg protocol.UDPMessage
	for {
		udpN, rAddr, err := e.conn.ReadFrom(udpBuf)
		if err != nil {
			e.CloseWithErr(err)
			return
		}
		if udpN > 0 {
			e.rx.Add(uint64(udpN))
		}
		if !e.touch() {
			return
		}

		if e.OriginalAddr != "" {
			// Use the original address in the opposite direction,
			// otherwise the QUIC clients or NAT on the client side
			// may not treat it as the same UDP session.
			rAddr = e.OriginalAddr
		}

		msg = protocol.UDPMessage{
			SessionID: e.ID,
			PacketID:  0,
			FragID:    0,
			FragCount: 1,
			Addr:      rAddr,
			Data:      udpBuf[:udpN],
		}
		err = sendMessageAutoFrag(e.IO, msgBuf, &msg)
		if err != nil {
			e.CloseWithErr(err)
			return
		}
	}
}

// sendMessageAutoFrag tries to send a UDP message as a whole first,
// but if it fails due to quic.DatagramTooLargeError, it tries again by
// fragmenting the message without allocating a fragment slice.
func sendMessageAutoFrag(io udpIO, buf []byte, msg *protocol.UDPMessage) error {
	err := io.SendMessage(buf, msg)
	if err == nil {
		return nil
	}
	var errTooLarge *quic.DatagramTooLargeError
	if !errors.As(err, &errTooLarge) {
		return err
	}
	maxSize := int(errTooLarge.MaxDatagramPayloadSize)
	maxPayloadSize := maxSize - msg.HeaderSize()
	if maxPayloadSize <= 0 {
		return nil
	}
	fullPayload := msg.Data
	fragCount := (len(fullPayload) + maxPayloadSize - 1) / maxPayloadSize
	if fragCount > 255 {
		return nil
	}
	pktID := uint16(rand.Uint32N(0xFFFF)) + 1
	fragMsg := *msg
	fragMsg.PacketID = pktID
	fragMsg.FragCount = uint8(fragCount)
	off := 0
	for fragID := uint8(0); off < len(fullPayload); fragID++ {
		end := off + maxPayloadSize
		if end > len(fullPayload) {
			end = len(fullPayload)
		}
		fragMsg.FragID = fragID
		fragMsg.Data = fullPayload[off:end]
		if err := io.SendMessage(buf, &fragMsg); err != nil {
			return err
		}
		off = end
	}
	return nil
}

// udpSessionManager manages the lifecycle of UDP sessions.
// Each UDP session is identified by a SessionID, and corresponds to a UDP connection.
// A UDP session is created when a UDP message with a new SessionID is received.
// Similar to standard NAT, a UDP session is destroyed when no UDP message is received
// for a certain period of time (specified by idleTimeout).
type udpSessionManager struct {
	io          udpIO
	ioReuse     udpIOReuse
	eventLogger udpEventLogger
	idleTimeout time.Duration

	// Single-entry cache accessed only from Run()/feed()'s single goroutine.
	lastSessionID uint32
	lastEntry     *udpSessionEntry

	mutex sync.RWMutex
	m     map[uint32]*udpSessionEntry
}

func newUDPSessionManager(io udpIO, eventLogger udpEventLogger, idleTimeout time.Duration) *udpSessionManager {
	ioReuse, _ := io.(udpIOReuse)
	return &udpSessionManager{
		io:          io,
		ioReuse:     ioReuse,
		eventLogger: eventLogger,
		idleTimeout: idleTimeout,
		m:           make(map[uint32]*udpSessionEntry),
	}
}

// Run runs the session manager main loop.
// Exit and returns error when the underlying io returns error (e.g. closed).
func (m *udpSessionManager) Run() error {
	defer m.cleanup()

	if m.ioReuse != nil {
		var msg protocol.UDPMessage
		for {
			if err := m.ioReuse.ReceiveMessageInto(&msg); err != nil {
				return err
			}
			m.feed(&msg)
		}
	}

	for {
		msg, err := m.io.ReceiveMessage()
		if err != nil {
			return err
		}
		m.feed(msg)
	}
}

func (m *udpSessionManager) cleanup() {
	// We use RLock here as we are only scanning the map, not deleting from it.
	m.mutex.RLock()
	entries := make([]*udpSessionEntry, 0, len(m.m))
	for _, entry := range m.m {
		entries = append(entries, entry)
	}
	m.mutex.RUnlock()

	for _, entry := range entries {
		// This eventually calls entry.ExitFunc,
		// where the m.mutex will be locked again to remove the entry from the map.
		entry.CloseWithErr(nil)
	}
}

func (m *udpSessionManager) feed(msg *protocol.UDPMessage) {
	var entry *udpSessionEntry
	if m.lastEntry != nil && m.lastSessionID == msg.SessionID && !m.lastEntry.closed.Load() {
		entry = m.lastEntry
	} else {
		m.mutex.RLock()
		entry = m.m[msg.SessionID]
		m.mutex.RUnlock()
	}

	// Create a new session if not exists
	if entry == nil || entry.closed.Load() {
		sessionID := msg.SessionID
		dialFunc := func(addr string) (UDPConn, error) {
			// Log the event
			m.eventLogger.New(sessionID, addr)
			// Dial target
			return m.io.UDP(addr)
		}
		exitFunc := func(exiting *udpSessionEntry, err error, upload, download uint64) {
			// Log the event
			m.eventLogger.Close(sessionID, err, upload, download)

			// Remove the session from the map only if it is still this entry
			m.mutex.Lock()
			if m.m[sessionID] == exiting {
				delete(m.m, sessionID)
			}
			m.mutex.Unlock()
		}

		entry = newUDPSessionEntry(sessionID, m.io, dialFunc, exitFunc, m.idleTimeout)

		// Insert the session into the map
		m.mutex.Lock()
		m.m[sessionID] = entry
		m.mutex.Unlock()
	}

	m.lastSessionID = msg.SessionID
	m.lastEntry = entry

	// Feed the message to the session
	// Feed (send) errors are ignored for now,
	// as some are temporary (e.g. invalid address)
	_, _ = entry.Feed(msg)
}

func (m *udpSessionManager) Count() int {
	m.mutex.RLock()
	defer m.mutex.RUnlock()
	return len(m.m)
}
