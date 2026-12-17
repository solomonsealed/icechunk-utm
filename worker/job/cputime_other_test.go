//go:build !unix && !js

package job

import "time"

// processCPU can't tell here.
func processCPU() (time.Duration, bool) { return 0, false }
