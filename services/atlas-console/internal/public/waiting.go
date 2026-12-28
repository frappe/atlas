package public

import "sync"

const (
	maximumWaiting           = 1000
	maximumWaitingPerAddress = 20
)

// waitingRoom limits the WebSockets that have not opened a console yet.
type waitingRoom struct {
	mutex     sync.Mutex
	total     int
	addresses map[string]int
}

// enter returns the function that leaves the room, or false when the room is full for this address.
func (w *waitingRoom) enter(address string) (func(), bool) {
	w.mutex.Lock()
	defer w.mutex.Unlock()

	if w.total >= maximumWaiting || w.addresses[address] >= maximumWaitingPerAddress {
		return nil, false
	}
	w.total++
	w.addresses[address]++

	return sync.OnceFunc(func() { w.leave(address) }), true
}

func (w *waitingRoom) leave(address string) {
	w.mutex.Lock()
	defer w.mutex.Unlock()

	w.total--
	w.addresses[address]--
	if w.addresses[address] == 0 {
		delete(w.addresses, address)
	}
}
