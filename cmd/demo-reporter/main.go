package main

import (
	"context"
	"time"

	"github.com/ntkumar/agentctl/clients/go/agentctl"
)

func main() {
	r, err := agentctl.NewReporter(agentctl.Options{ID: "underwriting-risk-2", Name: "Underwriting risk scorer",
		Model: "claude-haiku-4-5", URL: "http://127.0.0.1:7788", Interval: time.Second,
		Meta: map[string]string{"tenant": "northwind-mutual", "queue": "commercial-auto"}})
	if err != nil {
		panic(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	go r.Run(ctx)
	for i := 0; ctx.Err() == nil; i++ {
		r.AddUsage(agentctl.Usage{Input: 3200, Output: 410, CacheRead: 12000})
		r.Event("tool", "score_submission(sub=S-"+time.Now().Format("150405")+")")
		time.Sleep(4 * time.Second)
	}
}
