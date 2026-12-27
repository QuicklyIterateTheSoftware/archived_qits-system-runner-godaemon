package buildplane

// Beginning is how many Begins of exec are under way.
func (k *Keeper) Beginning(exec string) int {
	k.mu.Lock()
	defer k.mu.Unlock()
	if b := k.begins[exec]; b != nil {
		return b.n
	}
	return 0
}
