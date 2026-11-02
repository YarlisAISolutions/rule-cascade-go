package rulecascade

import (
	"regexp"
	"strconv"
)

// Version is the version of this runtime.
const Version = "1.0.0-alpha.11"

// SpecVersion is the newest version of the Rule Cascade specification this runtime implements
// (specification section 10), and BundleVersion the version of the bundle format it writes.
const (
	SpecVersion   = "1.1.0"
	BundleVersion = "1.0.0"
)

var versionPattern = regexp.MustCompile(`^([0-9]+)\.([0-9]+)\.([0-9]+)$`)

// operatorSince lists the operators added after 1.0 with the minor version that added them
// (specification 4.3).
var operatorSince = map[string]int{"isDate": 1, "isDateTime": 1}

// versionParts reads the major and minor number of a version: a string of three numbers. A
// number too large for an int is not read.
func versionParts(v any) (major, minor int, ok bool) {
	s, isString := v.(string)
	m := versionPattern.FindStringSubmatch(s)
	if !isString || m == nil {
		return 0, 0, false
	}
	major, err1 := strconv.Atoi(m[1])
	minor, err2 := strconv.Atoi(m[2])
	return major, minor, err1 == nil && err2 == nil
}

var specMajor, specMinor, _ = versionParts(SpecVersion)

// implements reports whether this runtime implements specification version v: the same major
// version as SpecVersion and a minor version no later than its own.
func implements(v any) bool {
	major, minor, ok := versionParts(v)
	return ok && major == specMajor && minor <= specMinor
}

// versionProblem is VERSION_UNSUPPORTED when this runtime does not implement version v.
func versionProblem(v any, what string) *LoadError {
	if implements(v) {
		return nil
	}
	shown, isString := v.(string)
	if !isString {
		shown = show(v)
	}
	return loadError("VERSION_UNSUPPORTED", "", "%s needs Rule Cascade %s; this runtime implements %s", what, shown, SpecVersion)
}

// minorOf returns the minor version of a version that implements accepted, and 0 otherwise.
func minorOf(v any) int {
	_, minor, _ := versionParts(v)
	return minor
}
