package integration_tests

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"strconv"
	"testing"
	"time"

	"github.com/apernet/quic-go"
	"github.com/apernet/quic-go/quicvarint"
	"github.com/quic-go/qpack"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/apernet/hysteria/core/v2/internal/integration_tests/mocks"
	"github.com/apernet/hysteria/core/v2/internal/protocol"
	"github.com/apernet/hysteria/core/v2/server"
)

// TestServerToleratesClientControlStreamEnd covers deployed clients (PandaCore
// before 1.9.6) that end their HTTP/3 control stream right after SETTINGS. The
// session must keep carrying proxied TCP streams after authentication.
func TestServerToleratesClientControlStreamEnd(t *testing.T) {
	for _, tc := range []struct {
		name string
		end  func(*quic.SendStream)
	}{
		{"closed", func(s *quic.SendStream) { _ = s.Close() }},
		{"reset", func(s *quic.SendStream) { s.CancelWrite(0) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testServerToleratesClientControlStreamEnd(t, tc.end)
		})
	}
}

func testServerToleratesClientControlStreamEnd(t *testing.T, endControl func(*quic.SendStream)) {
	udpConn, udpAddr, err := serverConn()
	require.NoError(t, err)
	auth := mocks.NewMockAuthenticator(t)
	auth.EXPECT().Authenticate(mock.Anything, mock.Anything, mock.Anything).Return(true, "nobody")
	s, err := server.NewServer(&server.Config{
		TLSConfig:     serverTLSConfig(),
		Conn:          udpConn,
		Authenticator: auth,
	})
	require.NoError(t, err)
	defer s.Close()
	go s.Serve()

	echoListener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	echoServer := &tcpEchoServer{Listener: echoListener}
	defer echoServer.Close()
	go echoServer.Serve()
	echoAddr := echoListener.Addr().String()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	qc, err := quic.DialAddr(ctx, udpAddr.String(),
		&tls.Config{InsecureSkipVerify: true, NextProtos: []string{"h3"}},
		&quic.Config{EnableDatagrams: true})
	require.NoError(t, err)
	defer qc.CloseWithError(0, "")

	ctrl, err := qc.OpenUniStream()
	require.NoError(t, err)
	// Stream type 0x00 (control), then an empty SETTINGS frame (type 0x04).
	_, err = ctrl.Write([]byte{0x00, 0x04, 0x00})
	require.NoError(t, err)

	authenticateRaw(t, qc)
	endControl(ctrl)

	// The old server-side failure closed the session right after the control
	// stream ended; leave it time to do so before using the session.
	time.Sleep(500 * time.Millisecond)
	for i := 0; i < 3; i++ {
		echoOverStream(t, ctx, qc, echoAddr, []byte("ping "+strconv.Itoa(i)))
	}
	select {
	case <-qc.Context().Done():
		t.Fatalf("server closed the session: %v", context.Cause(qc.Context()))
	default:
	}
}

// authenticateRaw sends the Hysteria auth request as a bare HTTP/3 request, so
// the test owns the control stream instead of an http3 client.
func authenticateRaw(t *testing.T, qc *quic.Conn) {
	t.Helper()
	var hb bytes.Buffer
	enc := qpack.NewEncoder(&hb)
	for _, f := range []qpack.HeaderField{
		{Name: ":method", Value: "POST"},
		{Name: ":scheme", Value: "https"},
		{Name: ":authority", Value: protocol.URLHost},
		{Name: ":path", Value: protocol.URLPath},
		{Name: "hysteria-auth", Value: "anything"},
		{Name: "hysteria-cc-rx", Value: "0"},
	} {
		require.NoError(t, enc.WriteField(f))
	}
	frame := quicvarint.Append(nil, 0x01) // HEADERS
	frame = quicvarint.Append(frame, uint64(hb.Len()))
	frame = append(frame, hb.Bytes()...)

	str, err := qc.OpenStream()
	require.NoError(t, err)
	_, err = str.Write(frame)
	require.NoError(t, err)
	require.NoError(t, str.Close())

	r := quicvarint.NewReader(str)
	typ, err := quicvarint.Read(r)
	require.NoError(t, err)
	require.EqualValues(t, 0x01, typ, "expected a HEADERS frame")
	length, err := quicvarint.Read(r)
	require.NoError(t, err)
	payload := make([]byte, length)
	_, err = io.ReadFull(str, payload)
	require.NoError(t, err)
	decode := qpack.NewDecoder().Decode(payload)
	for {
		f, err := decode()
		if errors.Is(err, io.EOF) {
			t.Fatal("auth response has no :status")
		}
		require.NoError(t, err)
		if f.Name == ":status" {
			require.Equal(t, strconv.Itoa(protocol.StatusAuthOK), f.Value)
			return
		}
	}
}

func echoOverStream(t *testing.T, ctx context.Context, qc *quic.Conn, addr string, data []byte) {
	t.Helper()
	str, err := qc.OpenStreamSync(ctx)
	require.NoError(t, err)
	defer str.Close()
	require.NoError(t, protocol.WriteTCPRequest(str, addr))
	ok, msg, err := protocol.ReadTCPResponse(str)
	require.NoError(t, err)
	require.True(t, ok, msg)
	_, err = str.Write(data)
	require.NoError(t, err)
	got := make([]byte, len(data))
	_, err = io.ReadFull(str, got)
	require.NoError(t, err)
	assert.Equal(t, data, got)
}
