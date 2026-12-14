package server

import (
	"errors"
	"io"
	"sync"
	"time"
)

var errDisconnect = errors.New("traffic logger requested disconnect")

const (
	copyBufferSize      = 16 * 1024
	largeCopyBufferSize = 64 * 1024
	// Upgrade to the large buffer after consecutive full reads (bulk stream),
	// and downgrade back to 16 KiB when a read is small so idle/interactive
	// connections keep the 16 KiB memory bound.
	bulkUpgradeStreak    = 2
	bulkDowngradeMaxRead = 4 * 1024
)

var (
	copyBufPool = sync.Pool{
		New: func() any {
			b := make([]byte, copyBufferSize)
			return &b
		},
	}
	largeCopyBufPool = sync.Pool{
		New: func() any {
			b := make([]byte, largeCopyBufferSize)
			return &b
		},
	}
)

func copyBufferLog(dst io.Writer, src io.Reader, log func(n uint64) bool) error {
	bufp := copyBufPool.Get().(*[]byte)
	buf := *bufp
	isLarge := false
	fullStreak := 0
	defer func() {
		if isLarge {
			largeCopyBufPool.Put(bufp)
		} else {
			copyBufPool.Put(bufp)
		}
	}()

	for {
		nr, er := src.Read(buf)
		if nr > 0 {
			if !log(uint64(nr)) {
				return errDisconnect
			}
			if _, ew := dst.Write(buf[:nr]); ew != nil {
				return ew
			}
			if !isLarge {
				if nr == len(buf) {
					fullStreak++
					if fullStreak >= bulkUpgradeStreak {
						copyBufPool.Put(bufp)
						bufp = largeCopyBufPool.Get().(*[]byte)
						buf = *bufp
						isLarge = true
					}
				} else {
					fullStreak = 0
				}
			} else if nr <= bulkDowngradeMaxRead {
				largeCopyBufPool.Put(bufp)
				bufp = copyBufPool.Get().(*[]byte)
				buf = *bufp
				isLarge = false
				fullStreak = 0
			}
		}
		if er != nil {
			if er == io.EOF {
				return nil
			}
			return er
		}
	}
}

func copyAdaptive(dst io.Writer, src io.Reader, stats *StreamStats, isTx bool, id string, l TrafficLogger, counter TrafficCounter) error {
	bufp := copyBufPool.Get().(*[]byte)
	buf := *bufp
	isLarge := false
	fullStreak := 0
	defer func() {
		if isLarge {
			largeCopyBufPool.Put(bufp)
		} else {
			copyBufPool.Put(bufp)
		}
	}()

	for {
		nr, er := src.Read(buf)
		if nr > 0 {
			n := uint64(nr)
			if stats != nil {
				stats.LastActiveTime.Store(time.Now())
				if isTx {
					stats.Tx.Add(n)
				} else {
					stats.Rx.Add(n)
				}
			}
			if counter != nil {
				var ok bool
				if isTx {
					ok = counter.Add(n, 0)
				} else {
					ok = counter.Add(0, n)
				}
				if !ok {
					return errDisconnect
				}
			} else if l != nil {
				var ok bool
				if isTx {
					ok = l.LogTraffic(id, n, 0)
				} else {
					ok = l.LogTraffic(id, 0, n)
				}
				if !ok {
					return errDisconnect
				}
			}
			if _, ew := dst.Write(buf[:nr]); ew != nil {
				return ew
			}
			if !isLarge {
				if nr == len(buf) {
					fullStreak++
					if fullStreak >= bulkUpgradeStreak {
						copyBufPool.Put(bufp)
						bufp = largeCopyBufPool.Get().(*[]byte)
						buf = *bufp
						isLarge = true
					}
				} else {
					fullStreak = 0
				}
			} else if nr <= bulkDowngradeMaxRead {
				largeCopyBufPool.Put(bufp)
				bufp = copyBufPool.Get().(*[]byte)
				buf = *bufp
				isLarge = false
				fullStreak = 0
			}
		}
		if er != nil {
			if er == io.EOF {
				return nil
			}
			return er
		}
	}
}

func copyTwoWayEx(id string, serverRw, remoteRw io.ReadWriter, l TrafficLogger, counter TrafficCounter, stats *StreamStats) error {
	errChan := make(chan error, 2)
	go copyDirToChan(errChan, serverRw, remoteRw, stats, false, id, l, counter)
	go copyDirToChan(errChan, remoteRw, serverRw, stats, true, id, l, counter)
	// Block until one of the two goroutines returns
	return <-errChan
}

func copyDirToChan(errChan chan<- error, dst io.Writer, src io.Reader, stats *StreamStats, isTx bool, id string, l TrafficLogger, counter TrafficCounter) {
	errChan <- copyAdaptive(dst, src, stats, isTx, id, l, counter)
}

// copyTwoWay is the "fast-path" version of copyTwoWayEx that does not log traffic but still updates stream stats.
func copyTwoWay(serverRw, remoteRw io.ReadWriter, stats *StreamStats) error {
	return copyTwoWayEx("", serverRw, remoteRw, nil, nil, stats)
}
