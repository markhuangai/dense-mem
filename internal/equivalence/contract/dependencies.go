package contract

import "fmt"

const MaxDependencyRecords = 2048

var ErrContextBound = fmt.Errorf("%w: equivalence context exceeds bound", ErrInvalid)
