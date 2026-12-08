// Package limits holds the in-process rate limits, throttles, audit samplers, the stream
// tracker and the metrics counters (src/server/limits.rs). Every type takes its clock from
// outside (the *At methods), so tests never sleep.
package limits
