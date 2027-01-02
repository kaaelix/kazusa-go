package models

import "sync"

// Ready tracks whether the server has finished reading its model catalog since startup
// (1:1 port of kazusa-ref `models/ready.ts`, #291).
// Until ready, automated background work (perception handoff/judging, background embedding,
// chat chunk indexing, and stories look-back) waits so calls never fail on unlisted models.
var (
	readyMu      sync.Mutex
	readySeq     uint64
	readyFlag    bool
	readyWaiting []func()
)

// ModelsReady reports whether models are ready to be called.
func ModelsReady() bool {
	readyMu.Lock()
	defer readyMu.Unlock()
	return readyFlag
}

// OnceModelsReady runs fn immediately if models are ready, otherwise queues it until ready.
func OnceModelsReady(fn func()) {
	if fn == nil {
		return
	}
	readyMu.Lock()
	if readyFlag {
		readyMu.Unlock()
		fn()
		return
	}
	readyWaiting = append(readyWaiting, fn)
	readyMu.Unlock()
}

// ModelsLoading marks models as loading for startup and returns a finish callback.
// Calling the returned func (including on error/timeout) marks models ready and drains waiters,
// unless a newer ModelsLoading call has superseded it.
func ModelsLoading() func() {
	readyMu.Lock()
	readySeq++
	seq := readySeq
	readyFlag = false
	readyMu.Unlock()

	return func() {
		readyMu.Lock()
		if readySeq != seq {
			readyMu.Unlock()
			return
		}
		readyFlag = true
		waiting := readyWaiting
		readyWaiting = nil
		readyMu.Unlock()
		for _, fn := range waiting {
			fn()
		}
	}
}

// ResetModelsReady resets readiness state to process start (for tests).
func ResetModelsReady() {
	readyMu.Lock()
	readySeq++
	readyFlag = false
	readyWaiting = nil
	readyMu.Unlock()
}
