// Command broker keeps a log of events on disk that many programs can read, each at its own pace.
package main

import (
	"errors"
	"time"
)

// record is one event in a partition. Offset and Time are set by the broker when it's appended.
type record struct {
	Offset int64
	Time   time.Time
	Key    []byte
	Value  []byte
}

var (
	errTooLarge = errors.New("too large")
	errDamaged  = errors.New("damaged")
)
