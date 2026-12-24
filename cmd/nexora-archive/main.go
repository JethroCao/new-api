// Command nexora-archive exports selected tasks for an authorized operator.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	archive "github.com/QuantumNous/new-api/integrations/nexora_archive"
	"github.com/QuantumNous/new-api/model"
)

func main() {
	user := flag.Int("user", 0, "numeric owner ID")
	tasks := flag.String("tasks", "", "comma-separated Nexora task IDs")
	date := flag.String("date", "", "UTC directory date YYYY-MM-DD (required without a history database)")
	out := flag.String("out", "", "new ZIP file path")
	flag.Parse()
	if *user <= 0 || *tasks == "" || *out == "" || flag.NArg() != 0 {
		flag.Usage()
		os.Exit(2)
	}
	var ids []string
	for id := range strings.SplitSeq(*tasks, ",") {
		id = strings.TrimSpace(id)
		if id == "" {
			flag.Usage()
			os.Exit(2)
		}
		ids = append(ids, id)
	}
	var opts archive.ExportOptions
	if *date != "" {
		day, err := time.Parse(time.DateOnly, *date)
		if err != nil {
			fmt.Fprintln(os.Stderr, "Invalid UTC date, expected YYYY-MM-DD")
			os.Exit(2)
		}
		opts.Day = day.Format("2006/01/02")
	}
	dsn := os.Getenv("NEXORA_ARCHIVE_HISTORY_DSN")
	if dsn == "" && opts.Day == "" {
		fmt.Fprintln(os.Stderr, "Provide -date for manifest exports or configure NEXORA_ARCHIVE_HISTORY_DSN for verified task lookup")
		os.Exit(2)
	}
	store, err := archive.OpenStore()
	if err != nil {
		fmt.Fprintln(os.Stderr, "Unable to initialize private archive storage")
		os.Exit(1)
	}
	if dsn != "" {
		db, err := openHistory(dsn)
		if err != nil {
			fmt.Fprintln(os.Stderr, "Unable to open the read-only task database")
			os.Exit(1)
		}
		pool, _ := db.DB()
		defer pool.Close()
		opts.Lookup = func(ctx context.Context, owner int, id string) (*model.Task, error) {
			return lookupHistory(ctx, db, owner, id)
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err = store.Export(ctx, *user, ids, *out, opts)
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Printf("Exported and verified %d task(s)\n", len(ids))
}
