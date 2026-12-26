// Sends the costliest queries known that the SQL page allows, several at once, the way
// the server does. clickhouse_memory.sh runs it. See there.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/argusxdr/argus/internal/storage"
)

// The error quotes the value that is not a UUID, and ClickHouse copies that many times,
// outside of the memory limits of a query. A longer value does not fit into the limits.
const worst = `SELECT toUUID(concat(a,a,a,a,a,a,a,a)) FROM (SELECT materialize(arrayStringConcat(arrayWithConstant(%d, a))) AS a
	FROM (SELECT materialize(arrayStringConcat(arrayWithConstant(10000, 'x'))) AS a))`

func main() {
	parallel := flag.Int("parallel", 4, "queries at once; ClickHouse allows 4")
	rounds := flag.Int("rounds", 8, "how often each is repeated")
	megabytes := flag.Int("megabytes", 120, "size of the value")
	flag.Parse()

	client, err := storage.NewQueryClient(os.Getenv("ARGUS_DATABASE_CLICKHOUSE_QUERY_DSN"))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	defer client.Close()

	var mu sync.Mutex
	var wg sync.WaitGroup
	results, reached := map[string]int{}, 0
	start := time.Now()
	for range *parallel {
		wg.Go(func() {
			for range *rounds {
				var err error
				// ClickHouse can still be busy with a query that this program gave up
				for wait := time.Now().Add(2 * time.Minute); ; time.Sleep(200 * time.Millisecond) {
					ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
					_, err = client.Query(ctx, fmt.Sprintf(worst, *megabytes*100/8))
					cancel()
					if !errors.Is(err, storage.ErrQueryBusy) || time.Now().After(wait) {
						break
					}
				}
				mu.Lock()
				text, _, _ := strings.Cut(fmt.Sprint(err), ":")
				results[text]++
				if errors.Is(err, storage.ErrQueryRejected) || errors.Is(err, storage.ErrQueryTooLarge) {
					reached++
				}
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	fmt.Printf("%d at once, %d MB, %d rounds: %v in %s\n", *parallel, *megabytes, *rounds, results, time.Since(start).Round(time.Second))
	if reached == 0 {
		fmt.Fprintln(os.Stderr, "no query got as far as the error with the value, so this shows nothing")
		os.Exit(1)
	}
}
