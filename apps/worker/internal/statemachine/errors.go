package statemachine

import "errors"

// ErrInvalidContract reports a contract the run workflow cannot rely on: an
// unknown enum value, a duplicated transition or a missing condition. It is
// returned instead of guessing a legal transition, so a malformed table fails
// loudly rather than silently advancing a run.
var ErrInvalidContract = errors.New("statemachine: invalid transition contract")
