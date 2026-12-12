package main

import (
	"strconv"
	"strings"
)

// version is set at build time: go build -ldflags "-X main.version=v1.0.0".
var version = "dev"

// accentPalette gives each major version its own color, so a rollout from v1
// to v2 is visible at a glance. Builds without a release version are gray.
var accentPalette = []string{
	"#2563eb", // v1 blue
	"#16a34a", // v2 green
	"#9333ea", // v3 purple
	"#ea580c", // v4 orange
	"#0891b2", // v5 teal
}

const devAccent = "#6b7280"

// majorVersion extracts N from "vN.x.y". It reports false for anything else,
// such as "dev" or "main-1a2b3c4".
func majorVersion(v string) (int, bool) {
	rest, ok := strings.CutPrefix(v, "v")
	if !ok {
		return 0, false
	}
	major, _, _ := strings.Cut(rest, ".")
	n, err := strconv.Atoi(major)
	if err != nil || n < 1 {
		return 0, false
	}
	return n, true
}

func accentFor(v string) string {
	n, ok := majorVersion(v)
	if !ok {
		return devAccent
	}
	return accentPalette[(n-1)%len(accentPalette)]
}

// badgeFor is the short label in the page header: "v2", or "dev".
func badgeFor(v string) string {
	if n, ok := majorVersion(v); ok {
		return "v" + strconv.Itoa(n)
	}
	return v
}
