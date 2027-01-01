package arena

// Text is the sink of a string that an arena gathers. Its bytes are at the end of the arena, and its capacity is the
// most that it takes.
type Text struct{ B []byte }

// Write adds b to the text, or nothing if it has no room for all of b.
func (t *Text) Write(b []byte) (int, error) {
	if len(b) > cap(t.B)-len(t.B) {
		return 0, ErrTooLarge
	}
	t.B = append(t.B, b...)
	return len(b), nil
}
