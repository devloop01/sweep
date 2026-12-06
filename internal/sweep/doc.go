//go:build darwin && arm64

// Package sweep finds build and cache folders under a directory, checks
// each again right before it goes, and moves them to the Trash. It also
// measures package managers' global caches and clears them with each
// tool's own command. DEVELOPMENT.md lists the safety rules.
package sweep
