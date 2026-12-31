// Command forget lists everything Encounter Builder holds of one person, and deletes it only
// when told to (oh8o9.3.4; 521-architect docs/architecture/delete-my-data.md): the modules
// they own, the runs they GM, the images of both, and their place on modules shared with them.
//
//	AWS_PROFILE=521-Staging-Admin go run ./cmd/forget -table encounter-builder-api-staging -sub 42 > 42.json
//	AWS_PROFILE=521-Staging-Admin go run ./cmd/forget -table encounter-builder-api-staging -sub 42 -delete
//
// The first prints it all as JSON, with counts on stderr. The second prints counts only. It
// can be run again after a failure; once it has finished, a run finds nothing.
//
// Before -delete: the person's account in auth-service is gone, 15 minutes have passed (their
// last token has expired), and, in production, Devon has said yes. What they released to
// Party Treasure or sent to Let's Roll is deleted there. Images of a module they deleted
// in the app before that deleted its images too (t72cl) can't be found: nothing says whose
// they were. Production had none.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"maps"
	"os"
	"slices"
	"strings"

	mapstore "github.com/521studios/encounter-builder-api/internal/maps"
	"github.com/521studios/encounter-builder-api/internal/store"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// buckets pairs each table with its own images, so a run can't mix environments.
var buckets = map[string]string{
	"encounter-builder-api-staging":    "521studios-staging-encounter-builder-maps",
	"encounter-builder-api-production": "521studios-production-encounter-builder-maps",
}

func main() {
	table, sub, del, err := parseArgs(os.Args[1:])
	if err != nil {
		log.Fatal(err)
	}
	ctx := context.Background()
	cfg, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion("us-east-2"))
	if err != nil {
		log.Fatalf("aws config: %v", err)
	}
	images := mapstore.New(s3.NewFromConfig(cfg), buckets[table])
	if err := run(ctx, os.Stdout, os.Stderr, store.New(dynamodb.NewFromConfig(cfg), table), images, sub, del); err != nil {
		log.Fatal(err)
	}
}

func parseArgs(args []string) (table, sub string, del bool, err error) {
	fs := flag.NewFlagSet("forget", flag.ContinueOnError)
	fs.StringVar(&table, "table", "", "encounter-builder-api-staging or encounter-builder-api-production")
	fs.StringVar(&sub, "sub", "", "the person's auth-service id")
	fs.BoolVar(&del, "delete", false, "delete it (default only lists)")
	if err := fs.Parse(args); err != nil {
		return "", "", false, err
	}
	if buckets[table] == "" || sub == "" || fs.NArg() > 0 {
		return "", "", false, errors.New("-table must be one of ours, -sub is required, and nothing may follow the flags")
	}
	return table, sub, del, nil
}

type items interface {
	PersonData(ctx context.Context, sub string) (store.PersonData, error)
	DeletePersonItems(ctx context.Context, d store.PersonData) error
}

type images interface {
	List(ctx context.Context, prefix string) ([]string, error)
	Delete(ctx context.Context, key string) error
}

func run(ctx context.Context, out, errOut io.Writer, st items, img images, sub string, del bool) error {
	d, err := st.PersonData(ctx, sub)
	if err != nil {
		return err
	}
	keys := []string{}
	for _, id := range d.ImageIDs {
		under, err := img.List(ctx, "maps/"+id+"/")
		if err != nil {
			return fmt.Errorf("list images: %w", err)
		}
		keys = append(keys, under...)
	}
	counts := map[string]int{"images": len(keys)}
	for _, it := range d.Items {
		counts[kind(it.PK)+" "+kind(it.SK)]++
	}
	verb := "found"
	if del {
		// Images first: the items say where they are.
		for _, k := range keys {
			if err := img.Delete(ctx, k); err != nil {
				return fmt.Errorf("delete image %s: %w", k, err)
			}
		}
		if err := st.DeletePersonItems(ctx, d); err != nil {
			return err
		}
		verb = "deleted"
	} else {
		// Counted above, but other people's names and ids aren't this person's data.
		theirs := []store.PersonItem{}
		for _, it := range d.Items {
			if !it.Others {
				theirs = append(theirs, it)
			}
		}
		enc := json.NewEncoder(out)
		enc.SetIndent("", " ")
		if err := enc.Encode(map[string]any{"sub": sub, "items": theirs, "images": keys}); err != nil {
			return err
		}
	}
	fmt.Fprintf(errOut, "%s for sub %s: %d items, %d images\n", verb, sub, len(d.Items), len(keys))
	for _, k := range slices.Sorted(maps.Keys(counts)) {
		fmt.Fprintf(errOut, "%6d %s\n", counts[k], k)
	}
	return nil
}

// kind is a key without its id: MODULE for MODULE#abc.
func kind(key string) string {
	k, _, _ := strings.Cut(key, "#")
	return k
}
