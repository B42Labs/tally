package instanceusage

import (
	"bytes"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/b42labs/tally/internal/engine/counters"
)

// InstanceLabel is the label every series of the expressions names its instance
// in.
const InstanceLabel = "instance_id"

// embeddedQueries is the file LoadQueries returns for the empty path.
//
//go:embed queries.yaml
var embeddedQueries []byte

// embeddedName is what an error of the embedded file calls it.
const embeddedName = "queries.yaml"

// cloudPlaceholder is the one placeholder an expression uses.
const cloudPlaceholder = "{cloud}"

// Queries are the MetricsQL expressions of a deployment. Each yields one series
// per instance, labelled InstanceLabel, and each holds the placeholder {cloud}.
type Queries struct {
	// CPU is in vCPUs in use.
	CPU string `yaml:"cpu"`
	// Memory is in GiB in use.
	Memory string `yaml:"memory"`
	// Network is in bytes per second, in and out together.
	Network string `yaml:"network"`
	// Disk is in bytes per second, read and written together.
	Disk string `yaml:"disk"`
	// Egress is in bytes per second sent. It is empty for a file without the
	// key, and nothing measures the sent bytes then.
	Egress string `yaml:"-"`
}

// queriesFile is a usage queries file as it is decoded. The egress key is a node
// because it is optional: that tells a file without the key from one that leaves
// its expression empty.
type queriesFile struct {
	Queries `yaml:",inline"`
	Egress  yaml.Node `yaml:"egress"`
}

// LoadQueries reads the usage queries file at path, and the embedded one for
// the empty path. The file holds the keys of Queries and no other, in one YAML
// document. It may leave out egress, which files written for a release without
// that key do.
//
// An expression is refused when it is missing or empty, uses a placeholder
// other than {cloud}, does not use {cloud}, or matches {cloud} with =~ or !~.
// label_replace is allowed beside {cloud}, unlike in the counter sources: the
// cloud is the only value substituted, and the file is the operator's. Every
// error starts with the path.
func LoadQueries(path string) (Queries, error) {
	name, data := path, embeddedQueries
	if path == "" {
		name = embeddedName
	} else {
		var err error
		if data, err = os.ReadFile(path); err != nil {
			return Queries{}, fmt.Errorf("%s: reading the usage queries: %w", name, err)
		}
	}

	queries, err := parseQueries(data)
	if err != nil {
		return Queries{}, fmt.Errorf("%s: %w", name, err)
	}
	return queries, nil
}

// parseQueries decodes the file and checks every expression. The error of an
// expression names its key.
func parseQueries(data []byte) (Queries, error) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)

	// A file without content yields no value to decode into, and is refused
	// below for the first key it does not hold.
	var file queriesFile
	if err := dec.Decode(&file); err != nil && !errors.Is(err, io.EOF) {
		return Queries{}, fmt.Errorf("parsing the usage queries: %w", err)
	}

	// Only the first document is decoded, so a second one would be dropped
	// without anything saying so.
	var extra queriesFile
	switch err := dec.Decode(&extra); {
	case errors.Is(err, io.EOF):
	case err != nil:
		return Queries{}, fmt.Errorf("parsing the usage queries: %w", err)
	default:
		return Queries{}, errors.New(
			"parsing the usage queries: the file holds more than one document, the keys belong in the first")
	}

	queries := file.Queries
	type entry struct{ key, expr string }
	entries := []entry{
		{"cpu", queries.CPU}, {"memory", queries.Memory}, {"network", queries.Network}, {"disk", queries.Disk},
	}
	if !file.Egress.IsZero() {
		if err := file.Egress.Decode(&queries.Egress); err != nil {
			return Queries{}, fmt.Errorf("egress: %w", err)
		}
		entries = append(entries, entry{"egress", queries.Egress})
	}
	for _, e := range entries {
		if err := checkExpression(e.expr); err != nil {
			return Queries{}, fmt.Errorf("%s: %w", e.key, err)
		}
	}
	return queries, nil
}

// checkExpression holds one expression to the rules LoadQueries states.
func checkExpression(expr string) error {
	if strings.TrimSpace(expr) == "" {
		return errors.New("the expression must be set")
	}
	for _, placeholder := range counters.PlaceholderPattern.FindAllString(expr, -1) {
		if placeholder != cloudPlaceholder {
			return fmt.Errorf("the expression uses the unknown placeholder %s", placeholder)
		}
	}
	if !strings.Contains(expr, cloudPlaceholder) {
		return fmt.Errorf("the expression must use %s, or it measures every cloud at once", cloudPlaceholder)
	}
	for _, matcher := range counters.RegexMatcher.FindAllString(expr, -1) {
		if strings.Contains(matcher, cloudPlaceholder) {
			return fmt.Errorf("the expression matches %s with =~ or !~, which reads the cloud name as a pattern; "+
				"match it with = or !=", cloudPlaceholder)
		}
	}
	return nil
}
