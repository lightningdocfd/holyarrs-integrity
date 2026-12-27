// Command holyarrs-integrity is a HolyArrs plugin that finds damaged video files; given file names it prints one JSON result per line.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"runtime/debug"
	"sync"
	"syscall"
	_ "time/tzdata" // the sandbox hides the system's time zones, so TZ would be read as UTC

	"github.com/lightningdocfd/holyarrs-integrity/check"
)

func main() {
	jobs := flag.Int("j", 4, "files checked at once")
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if flag.NArg() == 0 && os.Getenv("HOLYARRS_PLUGIN_DATA") != "" {
		log.SetFlags(0)
		log.SetOutput(os.Stdout)
		debug.SetMemoryLimit(256 << 20)
		if err := runPlugin(ctx); err != nil {
			log.Print(err)
			stop()
			os.Exit(1)
		}
		return
	}
	if flag.NArg() == 0 || *jobs < 1 {
		fmt.Fprintln(os.Stderr, "usage: holyarrs-integrity [-j N] file...")
		os.Exit(2)
	}
	paths := make(chan string)
	var wg sync.WaitGroup
	var mu sync.Mutex
	enc := json.NewEncoder(os.Stdout)
	anyBad := false
	for range *jobs {
		wg.Go(func() {
			for p := range paths {
				r := check.File(ctx, p)
				mu.Lock()
				anyBad = anyBad || r.Status == check.Bad
				if err := enc.Encode(r); err != nil {
					fmt.Fprintln(os.Stderr, err)
				}
				mu.Unlock()
			}
		})
	}
	for _, p := range flag.Args() {
		paths <- p
	}
	close(paths)
	wg.Wait()
	if anyBad {
		os.Exit(1)
	}
}
