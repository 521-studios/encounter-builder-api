// Command migrate copies EB's CAMPAIGN#<game_id> partitions into the module/run
// layout (oxgu.1), or back with -reverse. It is a dry run unless -write is given.
//
//	AWS_PROFILE=521-Staging-Admin go run ./cmd/migrate -table <table> -games games.csv          # dry run
//	AWS_PROFILE=521-Staging-Admin go run ./cmd/migrate -table <table> -games games.csv -write
//	AWS_PROFILE=521-Staging-Admin go run ./cmd/migrate -table <table> -reverse -write            # rollback
//	AWS_PROFILE=521-Staging-Admin go run ./cmd/migrate -table <table> -pointers -write           # backfill run pointers
//
// A forward write refuses a game that's already migrated: after the switch it would
// bring back encounters deleted through the app since (CAMPAIGN# is frozen). The one
// planned rerun, right after the switch deploys, passes -force.
//
// games.csv is exported from lets-roll (id, the GM's user id, name), with or
// without a header row:
//
//	select id, user_id, name from games;
//
// A campaign whose game isn't in the CSV is skipped and reported, never guessed.
// Take an on-demand DynamoDB backup before the first -write.
package main

import (
	"context"
	"encoding/csv"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"sort"
	"strings"

	"github.com/521studios/encounter-builder-api/internal/migrate"
	"github.com/521studios/encounter-builder-api/internal/store"
	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

func main() {
	table := flag.String("table", os.Getenv("ENCOUNTERS_TABLE"), "DynamoDB table")
	gamesCSV := flag.String("games", "", "CSV of game_id,gm_user_id,name (forward only)")
	write := flag.Bool("write", false, "write (default is a dry run)")
	reverse := flag.Bool("reverse", false, "copy module/run state back into CAMPAIGN# (rollback)")
	only := flag.String("game", "", "limit to one game id")
	force := flag.Bool("force", false, "allow a forward write to an already-migrated game (only the rerun right after the switch)")
	pointers := flag.Bool("pointers", false, "only re-put each game's default run, to backfill new run pointers (safe after the switch)")
	flag.Parse()
	if *table == "" {
		log.Fatal("-table (or ENCOUNTERS_TABLE) is required")
	}
	ctx := context.Background()
	awsCfg, err := awsconfig.LoadDefaultConfig(ctx)
	if err != nil {
		log.Fatal(err)
	}
	db := dynamodb.NewFromConfig(awsCfg)
	st := store.New(db, *table)

	ids, err := scanIDs(ctx, db, *table, "CAMPAIGN#")
	if err != nil {
		log.Fatal(err)
	}
	if *only != "" {
		ids = []string{*only}
	}
	mode := "DRY RUN"
	if *write {
		mode = "WRITE"
	}
	fmt.Printf("%s, %d campaigns in %s\n", mode, len(ids), *table)

	if *pointers {
		for _, id := range ids {
			line, err := migrate.Pointers(ctx, st, id, *write)
			if err != nil {
				log.Fatalf("game %s: %v", id, err)
			}
			fmt.Println(line)
		}
		return
	}

	if *reverse {
		for _, id := range ids {
			rep, err := migrate.Reverse(ctx, st, id, *write)
			if err != nil {
				log.Fatalf("game %s: %v", id, err)
			}
			fmt.Println(rep)
		}
		return
	}

	if *gamesCSV == "" {
		log.Fatal("-games is required")
	}
	games, err := readGames(*gamesCSV)
	if err != nil {
		log.Fatal(err)
	}
	var skipped []string
	for _, id := range ids {
		g, ok := games[id]
		if !ok {
			skipped = append(skipped, id)
			continue
		}
		rep, err := migrate.Forward(ctx, st, g, *write, *force)
		if err != nil {
			log.Fatalf("game %s: %v", id, err)
		}
		fmt.Println(rep)
	}
	if len(skipped) > 0 {
		fmt.Printf("SKIPPED (no GM in %s): %s\n", *gamesCSV, strings.Join(skipped, ", "))
	}
}

// scanIDs returns the distinct ids of partitions whose pk starts with prefix.
func scanIDs(ctx context.Context, db *dynamodb.Client, table, prefix string) ([]string, error) {
	seen := map[string]bool{}
	var start map[string]types.AttributeValue
	for {
		out, err := db.Scan(ctx, &dynamodb.ScanInput{
			TableName:                 aws.String(table),
			ProjectionExpression:      aws.String("pk"),
			FilterExpression:          aws.String("begins_with(pk, :p)"),
			ExpressionAttributeValues: map[string]types.AttributeValue{":p": &types.AttributeValueMemberS{Value: prefix}},
			ExclusiveStartKey:         start,
		})
		if err != nil {
			return nil, err
		}
		for _, it := range out.Items {
			if pk, ok := it["pk"].(*types.AttributeValueMemberS); ok {
				seen[strings.TrimPrefix(pk.Value, prefix)] = true
			}
		}
		if len(out.LastEvaluatedKey) == 0 {
			break
		}
		start = out.LastEvaluatedKey
	}
	ids := make([]string, 0, len(seen))
	for id := range seen {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids, nil
}

func readGames(path string) (map[string]migrate.Game, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	rows, err := csv.NewReader(f).ReadAll()
	if err != nil {
		return nil, err
	}
	games := map[string]migrate.Game{}
	for i, r := range rows {
		if len(r) < 2 {
			return nil, fmt.Errorf("%s line %d: want game_id,gm_user_id[,name]", path, i+1)
		}
		if i == 0 && r[0] == "id" {
			continue // header
		}
		g := migrate.Game{ID: strings.TrimSpace(r[0]), GMSub: strings.TrimSpace(r[1])}
		if len(r) > 2 {
			g.Name = r[2]
		}
		if g.ID == "" || g.GMSub == "" {
			return nil, errors.New(path + ": empty game id or GM id on line " + fmt.Sprint(i+1))
		}
		games[g.ID] = g
	}
	return games, nil
}
