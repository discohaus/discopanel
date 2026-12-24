// Published Java major versions and runtime image tags
package javaversions

import (
	"fmt"
	"strconv"
	"strings"
)

// Published Java major versions available as runtime images
var Supported = []int{8, 11, 17, 21, 25}

// Java versions with a published GraalVM image variant
var Graal = []int{21, 25}

// Returns the runtime image tag for a Java version
func Tag(major int) string {
	return fmt.Sprintf("java%d", major)
}

// Returns the GraalVM image tag for a Java version
func GraalTag(major int) string {
	return fmt.Sprintf("java%d-graal", major)
}

// Reports whether tag matches a published runtime image
func ValidTag(tag string) bool {
	for _, v := range Supported {
		if tag == Tag(v) {
			return true
		}
	}
	for _, v := range Graal {
		if tag == GraalTag(v) {
			return true
		}
	}
	return false
}

// Rounds a Java version up to a published release
func Published(required int) int {
	for _, supported := range Supported {
		if supported >= required {
			return supported
		}
	}
	return Supported[len(Supported)-1]
}

// Parses Java major version from a runtime tag
func TagMajor(tag string) int {
	if !ValidTag(tag) {
		return 0
	}
	n, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(tag, "java"), "-graal"))
	if err != nil {
		return 0
	}
	return n
}
