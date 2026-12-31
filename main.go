package main

import (
	"log"
	"net/http"
	"os"
	"time"
)

func main() {
	c, err := newConfig()
	if err != nil {
		panic(err)
	}
	log.Printf("event=skill2api_starting output_root=%s skills_dir=%s timeout_seconds=%d", c.OutputRoot, c.SkillsDir, int(c.Timeout.Seconds()))
	store := newStatusStore(c)
	manager := newTaskManager()
	if err := os.MkdirAll(c.OutputRoot, 0750); err != nil {
		panic(err)
	}
	if err := store.recoverRunning(); err != nil {
		panic(err)
	}
	log.Printf("event=skill2api_startup result=recovered_running_requests")
	svc := &service{store, manager, c}
	server := &http.Server{Addr: c.HTTPAddr, Handler: svc.routes(), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 90 * time.Second}
	log.Printf("event=http_listen addr=%s", c.HTTPAddr)
	log.Fatal(server.ListenAndServe())
}
