package main

import (
	"context"
	"time"

	"github.com/ntkumar/agentctl/clients/go/agentctl"
)

func main() {
	r, err := agentctl.NewReporter(agentctl.Options{ID: "nightly-summarizer-2", Name: "Nightly summarizer",
		Model: "claude-haiku-4-5", URL: "http://127.0.0.1:7788", Interval: time.Second,
		Meta: map[string]string{"tenant": "northwind", "queue": "daily-reports"}})
	if err != nil {
		panic(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	go r.Run(ctx)
	for i := 0; ctx.Err() == nil; i++ {
		r.AddUsage(agentctl.Usage{Input: 3200, Output: 410, CacheRead: 12000})
		r.Event("tool", "summarize_document(doc=D-"+time.Now().Format("150405")+")")
		time.Sleep(4 * time.Second)
	}
}
