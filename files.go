package main

import (
	"log"
	"os"
	"path/filepath"
	"sort"
	"time"
)

func listFiles(dir string) ([]string, error) {
	type fileEntry struct {
		path    string
		modTime time.Time
	}
	var entries []fileEntry
	err := filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if !info.IsDir() {
			rel, e := filepath.Rel(dir, path)
			if e != nil {
				return e
			}
			entries = append(entries, fileEntry{
				path:    filepath.ToSlash(rel),
				modTime: info.ModTime(),
			})
		}
		return nil
	})
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].modTime.Equal(entries[j].modTime) {
			return entries[i].path < entries[j].path
		}
		return entries[i].modTime.Before(entries[j].modTime)
	})
	files := make([]string, len(entries))
	for i, entry := range entries {
		files[i] = entry.path
	}
	return files, err
}

// captureExistingFiles preserves artifacts produced before an interrupted run.
func captureExistingFiles(v *taskStatus) {
	files, err := listFiles(workspaceFor(v.OutputDir).hostPath)
	if err != nil {
		log.Printf("event=skill2api_files request_id=%s result=list_failed error=%q", v.RequestID, err)
		return
	}
	v.Files = files
}
