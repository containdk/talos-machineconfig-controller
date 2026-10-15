package diff

import "errors"

// Compare parses both configurations, normalises them, and returns the changed
// paths with their class. Formatting, key order, comments and defaulted fields
// never count as changes.
func Compare(desired, actual []byte) (Result, error) {
	return Result{}, errors.New("not implemented")
}
