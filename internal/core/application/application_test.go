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
