package bbr

import (
	"testing"
	"time"

	"github.com/apernet/quic-go/congestion"
	"github.com/apernet/quic-go/monotime"
	"github.com/stretchr/testify/require"
)

type fixedRTT struct {
	congestion.RTTStatsProvider
	rtt time.Duration
}

func (r fixedRTT) MinRTT() time.Duration { return r.rtt }

func TestStartupBeforeBulkDownload(t *testing.T) {
	const (
		mss          = 1400
		rtt          = 360 * time.Millisecond
		burstPackets = 6
	)
	for _, tc := range []struct {
		name     string
		interval time.Duration
	}{
		{"request_response", rtt},
		{"continuous_small_transfers", 100 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := NewBbrSender(DefaultClock{}, mss, ProfileStandard)
			b.SetRTTStatsProvider(fixedRTT{rtt: rtt})
			start := monotime.Now()
			var sent, acked congestion.PacketNumber
			var flight congestion.ByteCount
			// Each small response fits in one burst. With overlapping
			// responses the pipe never empties, even on an idle link.
			for elapsed := time.Duration(0); elapsed < 7*time.Second; elapsed += 20 * time.Millisecond {
				now := start.Add(elapsed)
				if elapsed >= rtt && (elapsed-rtt)%tc.interval == 0 {
					var acks [burstPackets]congestion.AckedPacketInfo
					for i := range acks {
						acked++
						acks[i] = congestion.AckedPacketInfo{PacketNumber: acked, BytesAcked: mss}
					}
					b.OnCongestionEventEx(flight, now, acks[:], nil)
					flight -= mss * burstPackets
					require.True(t, b.InSlowStart(), "startup ended at %s with only small responses", elapsed)
				}
				if elapsed%tc.interval == 0 {
					for range burstPackets {
						sent++
						flight += mss
						b.OnPacketSent(now, flight, sent, mss, true)
					}
				}
			}
		})
	}
}

func TestStartupExitsOnSaturatedLink(t *testing.T) {
	const (
		mss = 1400
		rtt = 20 * time.Millisecond
	)
	b := NewBbrSender(DefaultClock{}, mss, ProfileStandard)
	b.SetRTTStatsProvider(fixedRTT{rtt: rtt})
	start := monotime.Now()
	var sent, acked congestion.PacketNumber
	var flight congestion.ByteCount
	// Keep a backlog at the sender. The link delivers one packet per ms.
	for elapsed := time.Duration(0); elapsed < time.Second && b.InSlowStart(); elapsed += time.Millisecond {
		now := start.Add(elapsed)
		if elapsed >= rtt && sent > acked {
			acked++
			b.OnCongestionEventEx(flight, now, []congestion.AckedPacketInfo{{PacketNumber: acked, BytesAcked: mss}}, nil)
			flight -= mss
		}
		for b.CanSend(flight) && b.HasPacingBudget(now) {
			sent++
			flight += mss
			b.OnPacketSent(now, flight, sent, mss, true)
		}
	}
	require.False(t, b.InSlowStart())
	capacity := BandwidthFromDelta(mss, time.Millisecond)
	require.InDelta(t, float64(capacity), float64(b.bandwidthEstimate()), 0.05*float64(capacity))
}

func TestSamplerFirstFlight(t *testing.T) {
	const (
		mss = 1400
		rtt = 100 * time.Millisecond
	)
	b := NewBbrSender(DefaultClock{}, mss, ProfileStandard)
	b.SetRTTStatsProvider(fixedRTT{rtt: rtt})
	now := monotime.Now()
	// quic-go includes the new packet in bytesInFlight, except for ACK-only packets.
	b.OnPacketSent(now, mss, 1, mss, true)
	b.OnPacketSent(now, mss, 2, 60, false)
	b.OnPacketSent(now, 2*mss, 3, mss, true)
	acks := []congestion.AckedPacketInfo{{PacketNumber: 1, BytesAcked: mss}, {PacketNumber: 3, BytesAcked: mss}}
	sample := b.sampler.OnCongestionEvent(now.Add(rtt), acks, nil, 0, infBandwidth, 1)
	require.Equal(t, BandwidthFromDelta(2*mss, rtt), sample.sampleMaxBandwidth)
	require.Equal(t, congestion.ByteCount(2*mss), sample.lastPacketSendState.bytesInFlight)
}

func TestSetMaxDatagramSizeRescalesPacketSizedWindows(t *testing.T) {
	const oldMaxDatagramSize = congestion.ByteCount(1000)
	const newMaxDatagramSize = congestion.ByteCount(1400)
	const initialCongestionWindowPackets = congestion.ByteCount(20)
	const maxCongestionWindowPackets = congestion.ByteCount(80)

	b := newBbrSender(
		DefaultClock{},
		oldMaxDatagramSize,
		initialCongestionWindowPackets*oldMaxDatagramSize,
		maxCongestionWindowPackets*oldMaxDatagramSize,
		ProfileStandard,
	)
	b.congestionWindow = b.initialCongestionWindow

	b.SetMaxDatagramSize(newMaxDatagramSize)

	require.Equal(t, initialCongestionWindowPackets*newMaxDatagramSize, b.initialCongestionWindow)
	require.Equal(t, maxCongestionWindowPackets*newMaxDatagramSize, b.maxCongestionWindow)
	require.Equal(t, minCongestionWindowPackets*newMaxDatagramSize, b.minCongestionWindow)
	require.Equal(t, initialCongestionWindowPackets*newMaxDatagramSize, b.congestionWindow)
}

func TestBandwidthSamplerStartsWithBoundedBuffers(t *testing.T) {
	sampler := newBandwidthSampler(roundTripCount(bandwidthWindowSize))

	require.Len(t, sampler.connectionStateMap.entries.ring, initialCongestionWindowPackets)
	require.Len(t, sampler.a0Candidates.ring, defaultCandidatesBufferSize)
}

func TestSetMaxDatagramSizeClampsCongestionWindow(t *testing.T) {
	const oldMaxDatagramSize = congestion.ByteCount(1000)
	const newMaxDatagramSize = congestion.ByteCount(1400)

	b := NewBbrSender(DefaultClock{}, oldMaxDatagramSize, ProfileStandard)
	b.congestionWindow = b.minCongestionWindow + oldMaxDatagramSize
	b.recoveryWindow = b.minCongestionWindow + oldMaxDatagramSize

	b.SetMaxDatagramSize(newMaxDatagramSize)

	require.Equal(t, b.minCongestionWindow, b.congestionWindow)
	require.Equal(t, b.minCongestionWindow, b.recoveryWindow)
}

func TestNewBbrSenderAppliesProfiles(t *testing.T) {
	testCases := []struct {
		name                                string
		profile                             Profile
		highGain                            float64
		highCwndGain                        float64
		congestionWindowGainConstant        float64
		numStartupRtts                      int64
		drainToTarget                       bool
		detectOvershooting                  bool
		bytesLostMultiplier                 uint8
		enableAckAggregationDuringStartup   bool
		expireAckAggregationInStartup       bool
		enableOverestimateAvoidance         bool
		reduceExtraAckedOnBandwidthIncrease bool
	}{
		{
			name:                         "standard",
			profile:                      ProfileStandard,
			highGain:                     defaultHighGain,
			highCwndGain:                 derivedHighCWNDGain,
			congestionWindowGainConstant: 2.0,
			numStartupRtts:               roundTripsWithoutGrowthBeforeExitingStartup,
			bytesLostMultiplier:          2,
		},
		{
			name:                                "conservative",
			profile:                             ProfileConservative,
			highGain:                            2.25,
			highCwndGain:                        1.75,
			congestionWindowGainConstant:        1.75,
			numStartupRtts:                      2,
			drainToTarget:                       true,
			detectOvershooting:                  true,
			bytesLostMultiplier:                 1,
			enableOverestimateAvoidance:         true,
			reduceExtraAckedOnBandwidthIncrease: true,
		},
		{
			name:                              "aggressive",
			profile:                           ProfileAggressive,
			highGain:                          3.0,
			highCwndGain:                      2.25,
			congestionWindowGainConstant:      2.5,
			numStartupRtts:                    4,
			bytesLostMultiplier:               2,
			enableAckAggregationDuringStartup: true,
			expireAckAggregationInStartup:     true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			b := NewBbrSender(DefaultClock{}, congestion.InitialPacketSize, tc.profile)
			require.Equal(t, tc.profile, b.profile)
			require.Equal(t, tc.highGain, b.highGain)
			require.Equal(t, tc.highCwndGain, b.highCwndGain)
			require.Equal(t, tc.congestionWindowGainConstant, b.congestionWindowGainConstant)
			require.Equal(t, tc.numStartupRtts, b.numStartupRtts)
			require.Equal(t, tc.drainToTarget, b.drainToTarget)
			require.Equal(t, tc.detectOvershooting, b.detectOvershooting)
			require.Equal(t, tc.bytesLostMultiplier, b.bytesLostMultiplierWhileDetectingOvershooting)
			require.Equal(t, tc.enableAckAggregationDuringStartup, b.enableAckAggregationDuringStartup)
			require.Equal(t, tc.expireAckAggregationInStartup, b.expireAckAggregationInStartup)
			require.Equal(t, tc.enableOverestimateAvoidance, b.sampler.IsOverestimateAvoidanceEnabled())
			require.Equal(t, tc.reduceExtraAckedOnBandwidthIncrease, b.sampler.maxAckHeightTracker.reduceExtraAckedOnBandwidthIncrease)
			require.Equal(t, b.highGain, b.pacingGain)
			require.Equal(t, b.highCwndGain, b.congestionWindowGain)
		})
	}
}

func TestParseProfile(t *testing.T) {
	profile, err := ParseProfile("")
	require.NoError(t, err)
	require.Equal(t, ProfileStandard, profile)

	profile, err = ParseProfile("Aggressive")
	require.NoError(t, err)
	require.Equal(t, ProfileAggressive, profile)

	_, err = ParseProfile("turbo")
	require.EqualError(t, err, `unsupported BBR profile "turbo"`)
}
