//go:build linux

package rdpdr

import (
	"bytes"
	"errors"
	"os"
	"runtime"
	"slices"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

// TestPortReadClose closes the port with one read taking input and
// another waiting. The cancellations precede the close reply. A handler
// shutdown instead retires both reads without sending either reply.
func TestPortReadClose(t *testing.T) {
	for _, kind := range portKinds {
		for _, how := range []string{"close", "shutdown"} {
			t.Run(kind.name+"/"+how, func(t *testing.T) {
				qh := newQueueHarness(t, kind.serial, "")
				qh.open()
				if kind.serial {
					qh.setTimeouts(0, 0, 0, 0, 0)
					qh.arriveAB()
				}
				first := qh.dispatch(IrpRead, readReq(4, 0))
				if kind.serial {
					qh.waitInQueue(0) // the first read has taken both bytes
				}
				second := qh.dispatch(IrpRead, readReq(1, 0))
				qh.expect("query during read", qh.dispatch(IrpDeviceControl, ioctlReq(ioctlSerialGetWaitMask, nil)),
					StatusSuccess, queryReply(kind.serial))
				for _, id := range []uint32{first, second} {
					if _, ok := qh.completion(id); ok {
						t.Fatalf("read %d finished before close", id)
					}
				}
				if how == "shutdown" {
					qh.shutdownReads()
					for _, id := range []uint32{first, second} {
						if msg, ok := qh.completion(id); ok {
							t.Errorf("shutdown sent read %d: %x", id, msg)
						}
					}
					return
				}
				closed := qh.dispatch(IrpClose, nil)
				qh.expect("close", closed, StatusSuccess, make([]byte, 5))
				qh.expect("active read", first, StatusCancelled, le32(0))
				qh.expect("waiting read", second, StatusCancelled, le32(0))
				qh.mu.Lock()
				order := slices.Clone(qh.order)
				qh.mu.Unlock()
				if !slices.Equal(order[len(order)-3:], []uint32{first, second, closed}) {
					t.Errorf("replies %v, want reads %d and %d before close %d", order, first, second, closed)
				}
				qh.open()
				if _, err := qh.master.WriteString("x\n"); err != nil {
					t.Fatal(err)
				}
				qh.expect("reopened port", qh.dispatch(IrpRead, readReq(1, 0)), StatusSuccess, readBytes("x"))
			})
		}
	}
}

// shutdownReads checks that no further input is needed for shutdown.
func (qh *queueHarness) shutdownReads() {
	qh.t.Helper()
	done := make(chan struct{})
	go func() {
		qh.h.Close()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		qh.t.Fatal("shutdown waited for port input")
	}
}

// TestPortReadJoin holds a successful read just before it returns.
// Close must retire the handle, wait for the worker and suppress stale
// data even when the underlying read itself did not report an error.
func TestPortReadJoin(t *testing.T) {
	for _, how := range []string{"close", "shutdown"} {
		t.Run(how, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				qh := newQueueHarness(t, false, "")
				qh.open()
				dev, ok := qh.h.devices[qh.devID].(*ParallelDevice)
				if !ok {
					t.Fatal("expected a parallel port")
				}
				started := make(chan uintptr, 1)
				release := make(chan struct{})
				req := &IORequest{DeviceID: qh.devID, CompletionID: 42, Payload: readReq(1, 0)}
				dev.read(qh.h, req, func(ph portHandle, buf []byte) (int, uint32) {
					started <- ph.fd
					<-release
					buf[0] = 'a'
					return 1, StatusSuccess
				})
				fd := <-started
				waiting := &IORequest{DeviceID: qh.devID, CompletionID: 44, Payload: readReq(1, 0)}
				dev.read(qh.h, waiting, func(portHandle, []byte) (int, uint32) {
					t.Error("a waiting read touched the device")
					return 0, StatusUnsuccessful
				})
				closed := make(chan struct{})
				go func() {
					if how == "close" {
						dev.HandleIRP(qh.h, &IORequest{DeviceID: qh.devID, FileID: qh.fileID, CompletionID: 43, MajorFn: IrpClose})
					} else {
						qh.h.Close()
					}
					close(closed)
				}()
				synctest.Wait()
				if _, open := dev.handle(); open {
					t.Error("close still admits requests")
				}
				select {
				case <-closed:
					t.Error("close returned while the read was running")
				default:
				}
				if err := syscall.Fstat(int(fd), &syscall.Stat_t{}); err != nil {
					t.Errorf("handle released before read returned: %v", err)
				}
				close(release)
				<-closed
				synctest.Wait()
				if how == "close" {
					qh.expect("held read", 42, StatusCancelled, le32(0))
					qh.expect("waiting read", 44, StatusCancelled, le32(0))
					qh.expect("close", 43, StatusSuccess, make([]byte, 5))
				} else {
					for _, id := range []uint32{42, 44} {
						if msg, ok := qh.completion(id); ok {
							t.Errorf("read %d published after shutdown: %x", id, msg)
						}
					}
				}
			})
		})
	}
}

// TestPortReadLimits fills the count and byte budgets independently.
// A single completed read must make room for exactly one replacement.
func TestPortReadLimits(t *testing.T) {
	for _, kind := range portKinds {
		for _, limit := range []string{"count", "bytes"} {
			t.Run(kind.name+"/"+limit, func(t *testing.T) {
				qh := newQueueHarness(t, kind.serial, "")
				qh.open()
				first := qh.dispatch(IrpRead, readReq(1, 0))
				count, size := 63, uint32(1)
				if limit == "bytes" {
					count, size = 1, (16<<20)-1
				}
				var before, after runtime.MemStats
				runtime.ReadMemStats(&before)
				pending := make([]uint32, 0, count+1)
				for range count {
					pending = append(pending, qh.dispatch(IrpRead, readReq(size, 0)))
				}
				qh.expectReadFull()
				runtime.ReadMemStats(&after)
				if used := after.TotalAlloc - before.TotalAlloc; used > 1<<20 {
					t.Errorf("queueing reads behind one byte allocated %d bytes", used)
				}
				if _, err := qh.master.WriteString("\n"); err != nil {
					t.Fatal(err)
				}
				qh.expect("first read", first, StatusSuccess, readBytes("\n"))
				pending = append(pending, qh.dispatch(IrpRead, readReq(1, 0)))
				qh.expectReadFull()
				qh.expect("close", qh.dispatch(IrpClose, nil), StatusSuccess, make([]byte, 5))
				for _, id := range pending {
					qh.expect("accepted read", id, StatusCancelled, le32(0))
				}
			})
		}
	}
}

// expectReadFull requires a refusal in the dispatch itself.
func (qh *queueHarness) expectReadFull() {
	qh.t.Helper()
	id := qh.dispatch(IrpRead, readReq(1, 0))
	msg, ok := qh.completion(id)
	if !ok || !bytes.Equal(msg, append(le32(StatusInsufficientResources), le32(0)...)) {
		qh.t.Fatalf("read %d past limit: got %x, want immediate refusal with zero length", id, msg)
	}
}

// TestPortRetry models a device outside Go's poller. A would-block
// result waits, a partial transfer reports progress without repeating
// it, and close ends the wait before a second attempt.
func TestPortRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		qh := newQueueHarness(t, false, os.DevNull)
		qh.open()
		dev, ok := qh.h.devices[qh.devID].(*ParallelDevice)
		if !ok {
			t.Fatal("expected a parallel port")
		}
		ph, ok := dev.handle()
		if !ok || ph.stopRetry == nil {
			t.Fatal("no retry signal on the non-pollable port")
		}
		start := time.Now()
		tries := 0
		n, err := ph.transfer([]byte("ab"), func([]byte) (int, error) {
			tries++
			switch tries {
			case 1:
				return 0, syscall.EAGAIN
			case 2:
				return 1, syscall.EAGAIN
			default:
				return 0, syscall.EIO
			}
		})
		if n != 1 || err != nil || tries != 2 || !time.Now().After(start) {
			t.Errorf("partial transfer: %d bytes, %v, %d attempts in %v", n, err, tries, time.Since(start))
		}
		result := make(chan error, 1)
		tries = 0
		go func() {
			_, err := ph.transfer(make([]byte, 1), func([]byte) (int, error) {
				tries++
				if tries == 1 {
					return 0, syscall.EAGAIN
				}
				return 1, nil
			})
			result <- err
		}()
		synctest.Wait()
		if tries != 1 || len(result) != 0 {
			t.Fatal("transfer did not wait for a retry")
		}
		qh.expect("close", qh.dispatch(IrpClose, nil), StatusSuccess, make([]byte, 5))
		synctest.Wait()
		if len(result) != 1 {
			t.Error("close did not interrupt the retry timer")
		}
		if err := <-result; !errors.Is(err, os.ErrClosed) || tries != 1 {
			t.Errorf("close during retry: %v after %d attempts, want closed after one", err, tries)
		}
		_, err = ph.transfer(make([]byte, 1), func([]byte) (int, error) {
			tries++
			return 1, nil
		})
		if !errors.Is(err, os.ErrClosed) || tries != 1 {
			t.Errorf("retired handle attempted I/O: %v after %d attempts", err, tries)
		}
	})
}
