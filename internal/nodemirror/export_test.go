package nodemirror

import "time"

// PullEnded waits for the pull of a replacement's image to end; between passes only.
func (a *Area) PullEnded() {
	if a.pulling != nil {
		<-a.pulling.done
	}
}

// UntilLook is untilLook of an area that looks at every interval given.
func (a *Area) UntilLook(every time.Duration) time.Duration {
	was := a.lookEvery
	a.lookEvery = every
	defer func() { a.lookEvery = was }()
	return a.untilLook()
}
