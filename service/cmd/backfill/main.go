// Command backfill puts the entry_id beside every pfsrd2 game_id in the stored encounters
// (quck.6.1): creature, hazard and affliction rows, loadouts, treasure, tables, and the ids
// inside modifications and Monster Lab records. It is a dry run, which only reads, unless
// -write is given.
//
//	AWS_PROFILE=521-Staging-Admin AWS_REGION=us-east-2 go run ./cmd/backfill -env staging          # dry run
//	AWS_PROFILE=521-Staging-Admin AWS_REGION=us-east-2 go run ./cmd/backfill -env staging -write
//
// Refs are only in MODULE# encounters: a run's PROGRESS# rows hold none, and the CAMPAIGN#
// rows are the frozen rollback copy, which the API doesn't serve.
//
// An id that doesn't come to exactly one entry is listed and left alone, never guessed. It
// is safe to run again: ids that already have an entry id are skipped. Before each -write in
// an environment: the API there ignores added entry ids (1e88d21), Devon has approved the
// run, and the table has an on-demand backup.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"time"

	"github.com/521studios/encounter-builder-api/internal/store"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
)

// resolveURLs pairs each environment's table with its own index, so a run can't mix them.
var resolveURLs = map[string]string{
	"staging":    "https://encounters.staging.521studios.com/api/pfsrd2/resolve",
	"production": "https://encounters.521studios.com/api/pfsrd2/resolve",
}

func main() {
	env, write, err := parseArgs(os.Args[1:])
	if err != nil {
		log.Fatal(err)
	}
	ctx := context.Background()
	cfg, err := awsconfig.LoadDefaultConfig(ctx)
	if err != nil {
		log.Fatalf("aws config: %v", err)
	}
	table, db := "encounter-builder-api-"+env, dynamodb.NewFromConfig(cfg)
	mode := "DRY RUN"
	if write {
		mode = "WRITE"
	}
	fmt.Printf("%s on %s\n", mode, table)
	rows, err := scan(ctx, db, table)
	if err != nil {
		log.Fatalf("scan: %v", err)
	}
	res := &resolver{url: resolveURLs[env], http: &http.Client{Timeout: 30 * time.Second}}
	if err := run(ctx, os.Stdout, rows, res.resolve, store.New(db, table), write); err != nil {
		log.Fatal(err)
	}
}

func parseArgs(args []string) (env string, write bool, err error) {
	fs := flag.NewFlagSet("backfill", flag.ContinueOnError)
	fs.StringVar(&env, "env", "", "staging or production")
	fs.BoolVar(&write, "write", false, "write (default is a dry run)")
	if err := fs.Parse(args); err != nil {
		return "", false, err
	}
	if resolveURLs[env] == "" || fs.NArg() > 0 {
		return "", false, errors.New("-env must be staging or production, and nothing may follow the flags")
	}
	return env, write, nil
}

// editor makes the one write here. It edits the encounter as it is stored now, and again if
// a save lands in between, so no one's change is overwritten.
type editor interface {
	EditModuleEncounter(ctx context.Context, moduleID, id string, edit func(json.RawMessage) (json.RawMessage, error)) error
}

type resolveFunc func(ctx context.Context, gameIDs []string) (map[string]answer, error)

// errNothing: a save, or another run, has filled the encounter since the scan.
var errNothing = errors.New("nothing left to fill")

type tally struct {
	had, fillable, written, deleted, failed int
	left                                    map[string]int // ids left alone, by reason
}

// run reports on every encounter and, with write, fills the ids that come to one entry.
func run(ctx context.Context, out io.Writer, rows []row, resolve resolveFunc, st editor, write bool) error {
	ids := missingIDs(rows)
	answers, err := resolve(ctx, ids)
	if err != nil {
		return fmt.Errorf("resolve: %w", err)
	}
	t := tally{left: map[string]int{}}
	for _, r := range rows {
		fillable, err := t.report(out, r, answers)
		if err == nil && write && fillable {
			var n int
			n, err = writeRow(ctx, st, r, answers)
			t.written += n
		}
		switch {
		case err == nil, errors.Is(err, errNothing):
		case errors.Is(err, store.ErrNotFound):
			t.deleted++
		default:
			t.failed++
			fmt.Fprintf(out, "FAILED module %s encounter %s: %v\n", r.moduleID, r.id, err)
		}
	}
	fmt.Fprintf(out, "%d encounters, %d distinct game_ids to resolve\n", len(rows), len(ids))
	fmt.Fprintf(out, "ids: %d already done, %d come to one entry, %d written\n", t.had, t.fillable, t.written)
	fmt.Fprintf(out, "left alone: %d ambiguous, %d gone, %d no match\n", t.left[ambiguous], t.left[entryGone], t.left[noMatch])
	fmt.Fprintf(out, "encounters: %d deleted since the scan, %d failed\n", t.deleted, t.failed)
	if t.failed > 0 {
		return fmt.Errorf("%d encounters failed; run again", t.failed)
	}
	return nil
}

// missingIDs lists each game_id that lacks an entry id once. An encounter that can't be
// read is skipped here; report returns its error.
func missingIDs(rows []row) []string {
	var ids []string
	seen := map[string]bool{}
	for _, r := range rows {
		_, res, _ := fill(r.payload, nil) // with no answers, every id is left
		for _, l := range res.left {
			if !seen[l.gameID] {
				seen[l.gameID] = true
				ids = append(ids, l.gameID)
			}
		}
	}
	return ids
}

// report counts one encounter's ids, lists those left alone, and says if any can be filled.
func (t *tally) report(out io.Writer, r row, answers map[string]answer) (fillable bool, err error) {
	if r.err != nil {
		return false, r.err
	}
	_, res, err := fill(r.payload, answers)
	if err != nil {
		return false, err
	}
	t.had += res.had
	t.fillable += res.filled
	for _, l := range res.left {
		t.left[l.reason]++
		fmt.Fprintf(out, "LEFT module %s encounter %s %q %s %q %s: %s", r.moduleID, r.id, r.name(), l.path, l.name, l.gameID, l.reason)
		for _, c := range l.candidates {
			fmt.Fprintf(out, "; %s %q %s", c.Type, c.Name, c.EntryID)
		}
		fmt.Fprintln(out)
	}
	return res.filled > 0, nil
}

// writeRow fills the encounter as it is stored now, not as it was scanned, and returns how
// many ids it filled.
func writeRow(ctx context.Context, st editor, r row, answers map[string]answer) (int, error) {
	filled := 0
	err := st.EditModuleEncounter(ctx, r.moduleID, r.id, func(now json.RawMessage) (json.RawMessage, error) {
		next, res, err := fill(now, answers)
		if filled = res.filled; err == nil && filled == 0 {
			err = errNothing
		}
		return next, err
	})
	if err != nil {
		return 0, err
	}
	return filled, nil
}
