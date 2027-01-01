//go:build race

package studio

// The race detector makes everything many times slower, so nothing is measured with it.
const raceDetector = true
