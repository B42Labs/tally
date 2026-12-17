package application_test

import (
	"testing"

	"github.com/b42labs/tally/internal/core/application"
)

func TestName(t *testing.T) {
	tests := []struct {
		name  string
		value string
		want  string
	}{
		// The word is part of stored documents and of the column defaults of both
		// databases, so it is spelled out here rather than read from the constant.
		{name: "the empty string", value: "", want: "untagged"},
		{name: "a value", value: "billing", want: "billing"},
		{name: "a value in another case", value: "Billing", want: "Billing"},
		// Only the empty string stands for a missing tag: a tenant who sets a
		// blank value gets that value back.
		{name: "a blank", value: " ", want: " "},
		// A tag that is literally the word belongs to the same group.
		{name: "the name of a resource without a tag", value: "untagged", want: "untagged"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := application.Name(tc.value); got != tc.want {
				t.Errorf("Name(%q) = %q, want %q", tc.value, got, tc.want)
			}
		})
	}
}

func TestClean(t *testing.T) {
	tests := []struct {
		name  string
		value string
		want  string
	}{
		{name: "a value without a NUL", value: "web shop", want: "web shop"},
		{name: "NULs inside and at the end", value: "we\x00b\x00", want: "web"},
		// Nothing is left of it, which is how a missing tag is reported.
		{name: "nothing but NULs", value: "\x00\x00", want: ""},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := application.Clean(tc.value); got != tc.want {
				t.Errorf("Clean(%q) = %q, want %q", tc.value, got, tc.want)
			}
		})
	}
}
