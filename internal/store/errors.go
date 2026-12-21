package store

import "errors"

// ErrStateUnreadable means state.json exists but could not be read; the
// caller must not save over it.
var ErrStateUnreadable = errors.New("state file unreadable")

// ErrStateCorrupt means state.json could not be parsed; the original was
// renamed aside, so an empty state may be saved in its place.
var ErrStateCorrupt = errors.New("state file corrupt")
