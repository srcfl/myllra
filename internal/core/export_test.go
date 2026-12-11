package core

// The delivery look's two ways, for tests that hold one against the other.
const (
	ScanSQL = scanSQL
	SeekSQL = seekSQL
)

// LookAboveSeekingOver is LookAbove that seeks when the range is longer than seekOver: 0
// always seeks, math.MaxInt64 never does.
var LookAboveSeekingOver = lookAbove

// FirstIDsFrom is the first message id at or after each time, as the overview finds it.
var FirstIDsFrom = firstIDsFrom
