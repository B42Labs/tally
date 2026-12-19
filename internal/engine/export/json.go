package export

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/b42labs/tally/internal/core/money"
	"github.com/b42labs/tally/internal/engine/corrections"
	"github.com/b42labs/tally/internal/engine/runs"
	"github.com/b42labs/tally/internal/engine/statements"
)

// RunFileName is the index every JSON export carries beside its documents.
const RunFileName = "run.json"

// The two prefixes a document file carries. What a regular run bills a project
// is a statement, and what a correction hands it is a credit note, so the name
// says which of the two a file holds without opening it.
const (
	statementPrefix  = "statement-"
	creditNotePrefix = "credit-note-"
)

// nameMaxLen is the longest a document file name renders to before it is named
// after its key's digest instead. NAME_MAX is 255 bytes on ext4, XFS and APFS,
// and writeFile hands os.CreateTemp the name with a pattern appended, which
// costs a further fifteen or so.
//
// A statement key has no bound of its own past the 512 bytes an event's cloud
// and project id each carry (internal/core/event: identifierMaxLen), and the
// double escaping below multiplies those: one project id of 240 plain ASCII
// characters, or of 26 characters that are not ASCII, renders past what a file
// name holds.
const nameMaxLen = 200

// JSONFiles writes a run as JSON files into a directory: one document per
// statement, run.json, which names the run, the pricing version it rated with,
// its stats, and one entry per document beside the file it was written to, and
// kickbacks.json, what the run settles for its partners. The settlement is
// written for every run and carries an empty beneficiary list where the run
// owes nobody. A run that carries a rollup writes one document per group beside
// the statements, which run.json names under rollup. It is the file
// implementation of BillingExporter.
type JSONFiles struct {
	// Dir is where the files are written. It is created, with every parent it
	// needs, when the export has rendered everything.
	Dir string
}

// DocumentFileName is the file one statement is written to: escapedName under
// the prefix the run's kind carries, statement- or credit-note-. The key is
// escaped twice and falls back to its digest past the length a file name holds,
// for the reasons escapedName gives.
//
// The roadmap writes this file as statement-{project}.json. External project
// ids are unique per cloud only, which is why a statement is stored under a key
// of both halves, and why the file is named after that key rather than after
// the project alone (author's decision of 2026-08-24).
func DocumentFileName(kind, key string) string {
	return escapedName(documentPrefix(kind), key)
}

// documentPrefix is the prefix the documents of a run's kind carry.
func documentPrefix(kind string) string {
	if kind == runs.KindCorrection {
		return creditNotePrefix
	}
	return statementPrefix
}

// uniqueName is the file one key is written to under a prefix, held apart from
// the names rendered before it: escapedName, or digestName where the name it
// renders is one folded already holds. The name is recorded in folded.
func uniqueName(folded map[string]bool, prefix, key string) string {
	name := escapedName(prefix, key)
	if folded[strings.ToLower(name)] {
		name = digestName(prefix, key)
	}
	folded[strings.ToLower(name)] = true
	return name
}

// escapedName is the file one key is written to under a prefix: the prefix, the
// key escaped, and .json.
//
// The key is escaped as a whole, and its halves are escaped already, so the
// slash between them becomes %2F and the percent of an escape inside a half
// becomes %25. The double escaping is what keeps the names apart: the cloud
// "os-prod/a" with project "b" and the cloud "os-prod" with project "a/b"
// render one key each, and escaping those keys once more renders one file name
// each rather than the same one twice.
//
// A key that renders past nameMaxLen is named after its SHA-256 digest instead:
// the pair such a name stands for is read off the index that carries it beside
// the file.
func escapedName(prefix, key string) string {
	name := prefix + url.PathEscape(key) + ".json"
	if len(name) <= nameMaxLen {
		return name
	}
	// A key no file system holds a name for is named after its digest instead.
	return digestName(prefix, key)
}

// digestName names a key after its SHA-256 under a prefix: the fallback for the
// two keys no escaped name serves, the one that renders past nameMaxLen and the
// one whose name a directory already holds under a different case.
func digestName(prefix, key string) string {
	return fmt.Sprintf("%s%x.json", prefix, sha256.Sum256([]byte(key)))
}

// runDocument is run.json. The field order is the order it is marshalled in.
// Nothing here records when the export ran: exporting one finalized run twice
// yields the same bytes, and a timestamp of the writing would be the one value
// that does not.
type runDocument struct {
	RunID string `json:"run_id"`
	Kind  string `json:"kind"`
	// The three nullable values are pointers, so what the run row carries as
	// NULL renders as null rather than as an empty string.
	CorrectsRunID  *string          `json:"corrects_run_id"`
	PeriodFrom     string           `json:"period_from"`
	PeriodTo       string           `json:"period_to"`
	Status         string           `json:"status"`
	PricingVersion *string          `json:"pricing_version"`
	Clouds         []string         `json:"clouds"`
	StartedAt      string           `json:"started_at"`
	CompletedAt    *string          `json:"completed_at"`
	Stats          json.RawMessage  `json:"stats"`
	Statements     []statementEntry `json:"statements"`
	// Rollup is absent from the index of an export that summed nothing under a
	// meta-project or a partner, which is every export no rollup was asked for.
	Rollup *rollupIndex `json:"rollup,omitempty"`
}

// statementEntry is one document in the index: the file it was written to, the
// pair it bills, and the total it carries. The two halves of the key are
// unescaped, so a reader of the index gets the cloud and the project id as the
// registry holds them.
type statementEntry struct {
	File      string       `json:"file"`
	Cloud     string       `json:"cloud"`
	ProjectID string       `json:"project_id"`
	Total     money.Amount `json:"total"`
	Currency  string       `json:"currency"`
}

// rollupIndex is what the index says about the rollup: the relation type the
// run was summed over, and one entry per group. The document list is empty
// rather than absent where the rollup reached no group, which is what says the
// run rolled nothing up.
type rollupIndex struct {
	RelationType string        `json:"relation_type"`
	Documents    []rollupEntry `json:"documents"`
}

// rollupEntry is one group in the index: the file it was written to, the
// virtual project it sums under, how many members it holds, and their total.
type rollupEntry struct {
	File      string       `json:"file"`
	Cloud     string       `json:"cloud"`
	ProjectID string       `json:"project_id"`
	Members   int          `json:"members"`
	Total     money.Amount `json:"total"`
	Currency  string       `json:"currency"`
}

// Export writes the run's documents, its settlement and its index into Dir.
// Everything is rendered before the directory is touched, so a statement whose
// key or whose stored document is refused leaves no directory and no file
// behind, and a write that fails takes the documents before it with it: an
// export that reports an error wrote nothing, rather than every document up to
// the bad one. The group documents of a run that carries a rollup are written
// between the statements and the settlement.
//
// run.json is written last, after every document it names and the settlement
// beside them are on stable storage, so a reader that picks the index up finds
// every file it points at and kickbacks.json next to them, on a node that came
// back from a power loss as well as on one that did not.
//
// The context is not read. What is left is writing a few files, which is not
// cancelable, and stopping halfway through would leave the directory holding
// part of an export.
func (j JSONFiles) Export(_ context.Context, run Run) error {
	index, documents, err := renderIndex(run)
	if err != nil {
		return err
	}

	kickbacks, err := KickbacksJSON(run)
	if err != nil {
		return err
	}

	body, err := marshal(index)
	if err != nil {
		return fmt.Errorf("rendering %s of run %s: %w", RunFileName, run.ID, err)
	}

	if err := prepareDir(j.Dir); err != nil {
		return err
	}
	files := make([]artifact, 0, len(documents)+1)
	for _, entry := range index.Statements {
		files = append(files, artifact{name: entry.File, body: documents[entry.File]})
	}
	// The rollup documents follow the statements they sum, so a reader that picks
	// one up finds every invoice it names beside it.
	if index.Rollup != nil {
		for _, entry := range index.Rollup.Documents {
			files = append(files, artifact{name: entry.File, body: documents[entry.File]})
		}
	}
	// The settlement goes in with the documents rather than after the index, so
	// it is on stable storage before run.json names the month. No document takes
	// its name away from it: DocumentFileName prefixes every one of them with
	// statement- or credit-note-, and RollupFileName every group's with rollup-.
	files = append(files, artifact{name: KickbacksJSONFileName, body: kickbacks})
	return writeIndexedFiles(j.Dir, files, artifact{name: RunFileName, body: body})
}

// RunJSON renders the run.json JSONFiles writes for the run: the index of the
// run, one entry per document beside the file the document is written to, and
// the rollup where the run carries one. The documents are rendered on the way,
// because a statement the export refuses refuses the index with it, so a reader
// that shows a run's index shows one only for a run an export writes.
func RunJSON(run Run) ([]byte, error) {
	index, _, err := renderIndex(run)
	if err != nil {
		return nil, err
	}
	body, err := marshal(index)
	if err != nil {
		return nil, fmt.Errorf("rendering %s of run %s: %w", RunFileName, run.ID, err)
	}
	return body, nil
}

// renderIndex renders what an export of the run writes beside the settlement:
// the index, and every document it names, keyed by the name the document is
// written under. A statement whose key or whose stored document is refused
// refuses the whole index, which is what keeps Export from touching the
// directory for such a run.
func renderIndex(run Run) (runDocument, map[string][]byte, error) {
	index := runDocument{
		RunID:      run.ID.String(),
		Kind:       run.Kind,
		PeriodFrom: instant(run.PeriodFrom),
		PeriodTo:   instant(run.PeriodTo),
		Status:     run.Status,
		Clouds:     run.Clouds,
		StartedAt:  instant(run.StartedAt),
		Stats:      run.Stats,
		// Non-nil, so a run that billed nobody renders an empty list rather than
		// a null: it has no statements, and a null would read as an export that
		// does not say.
		Statements: make([]statementEntry, 0, len(run.Statements)),
	}
	if run.CorrectsRunID != uuid.Nil {
		corrects := run.CorrectsRunID.String()
		index.CorrectsRunID = &corrects
	}
	if run.PricingVersion != "" {
		version := run.PricingVersion
		index.PricingVersion = &version
	}
	if !run.CompletedAt.IsZero() {
		completed := instant(run.CompletedAt)
		index.CompletedAt = &completed
	}

	documents := make(map[string][]byte, len(run.Statements))
	// The name every statement was written under, keyed by its statement key. A
	// rollup names the file of each of its members, and the name a document took
	// is not always the one its key renders: a member that pointed at the name
	// instead would point at a file the digest fallback below moved.
	written := make(map[string]string, len(run.Statements))
	// The names the run renders, folded to lower case. A case-insensitive file
	// system (APFS, SMB, NTFS) resolves two names that differ only in case to
	// one file, so the second rename would replace the first project's document
	// while run.json went on naming both, and an importer opening either name
	// would read one project's invoice under the other's. The second of such a
	// pair is named after its digest instead, which no fold collides with: a
	// project id is free text, so a pair that differs in case alone is valid
	// input rather than a corrupt one, and it is one file name that gives way
	// rather than the month's export.
	folded := make(map[string]bool, len(run.Statements))
	for _, statement := range run.Statements {
		cloud, projectID, err := statements.ParseKey(statement.Key)
		if err != nil {
			return runDocument{}, nil, fmt.Errorf("the statement %s of run %s: %w", statement.Key, run.ID, err)
		}
		document, err := RenderStatement(run.ID, run.Kind, statement)
		if err != nil {
			return runDocument{}, nil, err
		}
		name := uniqueName(folded, documentPrefix(run.Kind), statement.Key)
		documents[name] = document
		written[statement.Key] = name
		index.Statements = append(index.Statements, statementEntry{
			File:      name,
			Cloud:     cloud,
			ProjectID: projectID,
			Total:     money.NewAmount(statement.Total),
			Currency:  statement.Currency,
		})
	}

	if run.Rollup != nil {
		index.Rollup = &rollupIndex{
			RelationType: run.Rollup.RelationType,
			// Non-nil, for the reason the statement list is: a rollup that reached
			// no group renders an empty list rather than a null.
			Documents: make([]rollupEntry, 0, len(run.Rollup.Groups)),
		}
		// In the order the rollup holds them, which BuildRollup sorted by key.
		for _, group := range run.Rollup.Groups {
			body, err := renderRollup(run, *run.Rollup, group, written)
			if err != nil {
				return runDocument{}, nil, err
			}
			// Two targets whose keys differ in ASCII case alone resolve to one file
			// on APFS, SMB and NTFS, so the second of such a pair takes its digest
			// name, the way the second of two such statements does.
			name := uniqueName(folded, rollupPrefix, group.Key)
			documents[name] = body
			index.Rollup.Documents = append(index.Rollup.Documents, rollupEntry{
				File:      name,
				Cloud:     group.Cloud,
				ProjectID: group.ProjectID,
				Members:   len(group.Members),
				Total:     money.NewAmount(group.Total),
				Currency:  group.Currency,
			})
		}
	}
	return index, documents, nil
}

// RenderStatement re-renders one stored document the way the JSON export writes
// it. The document is decoded by decodeDocument and marshalled again, which is
// what turns the key order JSONB stores an object in back into the field order
// the concept prints it in.
//
// The bytes are the file DocumentFileName names, and JSONFiles writes them from
// here, so a reader that shows a statement's file shows what an export of the
// run writes rather than a copy of it. Of the statement only the key and the
// document are read, and the run id names the run in an error.
func RenderStatement(runID uuid.UUID, kind string, statement statements.Statement) ([]byte, error) {
	document, err := decodeDocument(runID, kind, statement)
	if err != nil {
		return nil, err
	}

	body, err := marshal(document)
	if err != nil {
		return nil, fmt.Errorf("rendering the document of statement %s of run %s: %w",
			statement.Key, runID, err)
	}
	return body, nil
}

// decodeDocument decodes one stored document into the type the run's kind
// renders: a *statements.Document, or a *corrections.CreditNote for a
// correction. Unknown fields are refused rather than dropped: a document the
// engine's own types do not hold every field of is one this version cannot
// render without losing part of it. Of the statement only the key and the
// document are read, and the run id names the run in an error.
func decodeDocument(runID uuid.UUID, kind string, statement statements.Statement) (any, error) {
	decoder := json.NewDecoder(bytes.NewReader(statement.Document))
	decoder.DisallowUnknownFields()

	var document any = &statements.Document{}
	if kind == runs.KindCorrection {
		document = &corrections.CreditNote{}
	}
	if err := decoder.Decode(document); err != nil {
		return nil, fmt.Errorf("decoding the stored document of statement %s of run %s: %w",
			statement.Key, runID, err)
	}
	return document, nil
}

// marshal renders one artifact the way every JSON file of an export is
// rendered: indented by two spaces and closed by a newline, so a file reads in
// a terminal and ends the way a text file does.
func marshal(document any) ([]byte, error) {
	body, err := json.MarshalIndent(document, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(body, '\n'), nil
}

// instant renders a timestamp the way every export renders one: UTC and RFC
// 3339, at the precision the value carries, so a whole second renders without a
// fraction.
func instant(t time.Time) string {
	return t.UTC().Format(time.RFC3339Nano)
}
