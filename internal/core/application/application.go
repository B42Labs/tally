// Package application names the application a resource belongs to, the value of
// the one metadata key an operator configured for a cloud. It holds the single
// name of a resource without one, so that every group, document and export
// spells it the same way.
package application

import "strings"

// Untagged is the application of a resource that names none. A resource whose
// tag is literally this word belongs to the same group by definition, so no
// group is counted twice.
const Untagged = "untagged"

// Name is the application a tag value stands for: Untagged for the empty
// string, which is how a resource without the tag is reported, and the value
// itself otherwise.
func Name(value string) string {
	if value == "" {
		return Untagged
	}
	return value
}

// Clean is a tag value as an event may carry it: without the NUL characters a
// tenant can put in. PostgreSQL stores none and ingest refuses a whole event
// that holds one, so the value would cost the resource its events. Every reader
// of a tag cleans it, because a sync compares what it read with what an event
// left in the projection.
func Clean(value string) string {
	return strings.ReplaceAll(value, "\x00", "")
}
