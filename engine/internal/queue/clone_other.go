//go:build !darwin

package queue

import "errors"

func clone(from, to string) error { return errors.ErrUnsupported }
