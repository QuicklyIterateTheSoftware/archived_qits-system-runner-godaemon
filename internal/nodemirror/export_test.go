package nodemirror

// PullEnded waits for the pull of a replacement's image to end; between passes only.
func (a *Area) PullEnded() {
	if a.pulling != nil {
		<-a.pulling.done
	}
}

// HoldWaitsNow is HoldWaits while the hold is on, "" otherwise: what an image
// build would be told, without noting that one waited.
func (a *Area) HoldWaitsNow() string {
	if a.holding() {
		return HoldWaits
	}
	return ""
}
