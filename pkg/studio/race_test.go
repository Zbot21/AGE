//go:build race

package studio

// The race detector makes everything many times slower.
const raceDetector = true
