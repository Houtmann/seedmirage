package emulation

// newKey draws a key according to the profile pattern (e.mu held, e.p.Key non-nil).
func (e *Emulator) newKey() string {
	return string(e.p.c.key.Generate(e.rng))
}
