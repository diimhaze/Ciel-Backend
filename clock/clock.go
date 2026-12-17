package clock

import "time"

var (
	epochWallMs    = time.Now().UnixMilli()
	epochMonotonic = time.Now()
)

func NowMs() int64 {
	elapsed := time.Since(epochMonotonic).Milliseconds()
	return epochWallMs + elapsed
}
