package main

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/Lupino/go-periodic"
	"log"
	"os"
	"strings"
	"time"
)

func parseArgs[T any](job periodic.Job, out *T) error {
	if strings.TrimSpace(job.Args) == "" {
		return errors.New("job args is empty")
	}
	return json.Unmarshal([]byte(job.Args), out)
}
func marshalJobResponse(requestID string, payload any) []byte {
	data, err := json.Marshal(payload)
	if err != nil {
		log.Printf("event=skill2api_response request_id=%s result=encode_failed", requestID)
		data, _ = json.Marshal(map[string]string{
			"request_id": requestID, "status": "failed",
			"error": "worker response could not be encoded",
		})
	}
	return data
}

func doneJSON(job periodic.Job, payload any) {
	if err := job.Done(marshalJobResponse(job.Name, payload)); err != nil {
		log.Printf("event=skill2api_response request_id=%s result=send_failed error=%q", job.Name, err)
	}
}

func failJSON(job periodic.Job, message string) {
	doneJSON(job, map[string]string{
		"request_id": job.Name, "status": "failed", "error": message,
	})
}

func queuedGenerateResponse(requestID, nodeID string) generateResponse {
	return generateResponse{RequestID: requestID, Status: "queued", NodeID: nodeID}
}

func rejectGenerate(job periodic.Job, c config, err error) {
	doneJSON(job, map[string]any{
		"request_id": job.Name, "node_id": c.NodeID,
		"status": "rejected", "error": err.Error(),
	})
}

func handleGenerate(job periodic.Job, store *statusStore, manager *taskManager, c config) {
	var req generateRequest
	if err := parseArgs(job, &req); err != nil {
		log.Printf("event=skill2api_generate request_id=%s result=invalid_args error=%q", req.RequestID, err)
		rejectGenerate(job, c, errors.New("invalid generation arguments"))
		return
	}
	if strings.TrimSpace(req.RequestID) == "" {
		req.RequestID = job.Name
	} else if req.RequestID != job.Name {
		log.Printf("event=skill2api_generate request_id=%s result=request_id_mismatch job_name=%s", req.RequestID, job.Name)
		rejectGenerate(job, c, errors.New("request_id does not match job name"))
		return
	}
	svc := service{store, manager, c}
	if _, err := svc.submit(req, false, true, nil); err != nil {
		rejectGenerate(job, c, err)
		return
	}
	doneJSON(job, queuedGenerateResponse(req.RequestID, c.NodeID))
}
func handleStatus(job periodic.Job, store *statusStore, c config) {
	var req statusRequest
	if strings.TrimSpace(job.Args) != "" {
		if err := parseArgs(job, &req); err != nil {
			log.Printf("event=skill2api_status request_id=%s result=invalid_args", req.RequestID)
			failJSON(job, "invalid status request")
			return
		}
	}
	if strings.TrimSpace(req.RequestID) == "" {
		req.RequestID = job.Name
	} else if req.RequestID != job.Name {
		log.Printf("event=skill2api_status request_id=%s result=request_id_mismatch job_name=%s", req.RequestID, job.Name)
		failJSON(job, "request_id must match job name")
		return
	}
	if !validID(req.RequestID) {
		log.Printf("event=skill2api_status request_id=%s result=invalid_args", req.RequestID)
		failJSON(job, "invalid request_id")
		return
	}
	v, err := store.read(req.RequestID)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			log.Printf("event=skill2api_status request_id=%s result=not_found", req.RequestID)
			doneJSON(job, map[string]any{"request_id": req.RequestID, "status": "not_found", "error": "request not found"})
			return
		}
		log.Printf("event=skill2api_status request_id=%s result=corrupt error=%q", req.RequestID, err)
		doneJSON(job, map[string]any{"request_id": req.RequestID, "status": "failed", "error": err.Error()})
		return
	}
	if files, listErr := listFiles(workspaceFor(v.OutputDir).hostPath); listErr != nil {
		log.Printf("event=skill2api_status request_id=%s result=file_list_failed error=%q", req.RequestID, listErr)
	} else {
		v.Files = files
	}
	response, outputErr := statusWithLogOutput(v, c.MaxOutput)
	if outputErr != nil {
		log.Printf("event=skill2api_status request_id=%s result=log_read_failed error=%q", req.RequestID, outputErr)
	}
	doneJSON(job, response)
}

func handleFile(job periodic.Job, store *statusStore, c config) {
	var req fileRequest
	if err := parseArgs(job, &req); err != nil {
		log.Printf("event=skill2api_file request_id=%s result=invalid_args", job.Name)
		doneJSON(job, map[string]any{"request_id": job.Name, "status": "failed", "error": "invalid file request"})
		return
	}
	if strings.TrimSpace(req.RequestID) == "" {
		req.RequestID = job.Name
	} else if req.RequestID != job.Name {
		log.Printf("event=skill2api_file request_id=%s result=request_id_mismatch job_name=%s", req.RequestID, job.Name)
		doneJSON(job, map[string]any{"request_id": job.Name, "status": "failed", "error": "request_id must match job name"})
		return
	}
	if !validID(req.RequestID) {
		log.Printf("event=skill2api_file request_id=%s result=invalid_request_id", req.RequestID)
		doneJSON(job, map[string]any{"request_id": req.RequestID, "status": "failed", "error": "invalid request_id"})
		return
	}
	v, err := store.read(req.RequestID)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			doneJSON(job, map[string]any{"request_id": req.RequestID, "status": "not_found", "error": "request not found"})
			return
		}
		log.Printf("event=skill2api_file request_id=%s result=status_read_failed error=%q", req.RequestID, err)
		doneJSON(job, map[string]any{"request_id": req.RequestID, "status": "failed", "error": err.Error()})
		return
	}
	data, err := readTaskFile(workspaceFor(v.OutputDir).hostPath, req.FilePath, c.MaxFileBytes)
	if err != nil {
		log.Printf("event=skill2api_file request_id=%s result=file_read_failed error=%q", req.RequestID, err)
		doneJSON(job, map[string]any{"request_id": req.RequestID, "status": "failed", "error": err.Error()})
		return
	}
	uploadTimeout := c.UploadTimeout
	if uploadTimeout <= 0 {
		uploadTimeout = fileUploadTimeout
	}
	ctx, cancel := context.WithTimeout(context.Background(), uploadTimeout)
	file, uploadURL, err := uploadTemporaryFile(ctx, c, req, data)
	cancel()
	if err != nil {
		log.Printf("event=skill2api_file request_id=%s result=upload_failed error=%q", req.RequestID, err)
		doneJSON(job, map[string]any{"request_id": req.RequestID, "status": "failed", "error": err.Error()})
		return
	}
	log.Printf("event=skill2api_file request_id=%s result=uploaded bytes=%d", req.RequestID, len(data))
	doneJSON(job, map[string]any{"request_id": req.RequestID, "status": "succeeded", "file": file, "url": uploadURL})
}

func handleFileDelivery(job periodic.Job, store *statusStore, c config) {
	var req fileDeliveryRequest
	if err := parseArgs(job, &req); err != nil {
		doneJSON(job, map[string]any{"delivery_id": job.Name, "status": "failed", "error": "invalid file delivery request"})
		return
	}
	if strings.TrimSpace(req.DeliveryID) == "" {
		req.DeliveryID = job.Name
	}
	if req.DeliveryID != job.Name || !validID(req.DeliveryID) || !validID(req.RequestID) {
		doneJSON(job, map[string]any{"delivery_id": job.Name, "status": "failed", "error": "invalid delivery identifier"})
		return
	}
	v, err := store.read(req.RequestID)
	if err != nil {
		doneJSON(job, map[string]any{"request_id": req.RequestID, "delivery_id": req.DeliveryID, "status": "not_found", "error": "request not found"})
		return
	}
	data, err := readTaskFile(workspaceFor(v.OutputDir).hostPath, req.FilePath, c.MaxFileBytes)
	if err != nil {
		doneJSON(job, map[string]any{"request_id": req.RequestID, "delivery_id": req.DeliveryID, "status": "failed", "error": err.Error()})
		return
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	delivery := fileDeliveryStatus{
		RequestID: req.RequestID, DeliveryID: req.DeliveryID, FilePath: req.FilePath,
		FileKey: fileKeyForData(data), Status: "running", CreatedAt: now,
	}
	execute, err := store.startDelivery(delivery)
	if err != nil {
		doneJSON(job, map[string]any{"request_id": req.RequestID, "delivery_id": req.DeliveryID, "status": "failed", "error": err.Error()})
		return
	}
	if !execute {
		delivery, err = store.readDelivery(req.RequestID, req.DeliveryID)
		if err != nil {
			doneJSON(job, map[string]any{"request_id": req.RequestID, "delivery_id": req.DeliveryID, "status": "failed", "error": err.Error()})
			return
		}
		log.Printf("event=skill2api_file_delivery request_id=%s delivery_id=%s result=reused file_key=%s", req.RequestID, req.DeliveryID, delivery.FileKey)
		doneJSON(job, delivery)
		return
	}
	file, uploadURL, attempts, uploadErr := uploadTemporaryFileWithRetry(c, fileRequest{
		RequestID: req.RequestID, FilePath: req.FilePath, Environment: req.Environment,
	}, data)
	delivery.Attempts = attempts
	delivery.FinishedAt = time.Now().UTC().Format(time.RFC3339Nano)
	if uploadErr != nil {
		delivery.Status, delivery.Error = "failed", uploadErr.Error()
		log.Printf("event=skill2api_file_delivery request_id=%s delivery_id=%s result=failed attempts=%d error=%q", req.RequestID, req.DeliveryID, attempts, uploadErr)
	} else {
		delivery.Status, delivery.File, delivery.URL = "succeeded", file, uploadURL
		log.Printf("event=skill2api_file_delivery request_id=%s delivery_id=%s result=succeeded attempts=%d file_key=%s", req.RequestID, req.DeliveryID, attempts, delivery.FileKey)
	}
	if err := store.finishDelivery(delivery); err != nil {
		delivery.Status, delivery.Error = "failed", err.Error()
	}
	doneJSON(job, delivery)
}

func handleFileDeliveryStatus(job periodic.Job, store *statusStore) {
	var req fileDeliveryStatusRequest
	if err := parseArgs(job, &req); err != nil || req.DeliveryID != job.Name || !validID(req.RequestID) || !validID(req.DeliveryID) {
		doneJSON(job, map[string]any{"delivery_id": job.Name, "status": "failed", "error": "invalid file delivery status request"})
		return
	}
	delivery, err := store.readDelivery(req.RequestID, req.DeliveryID)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			doneJSON(job, map[string]any{"request_id": req.RequestID, "delivery_id": req.DeliveryID, "status": "queued"})
			return
		}
		doneJSON(job, map[string]any{"request_id": req.RequestID, "delivery_id": req.DeliveryID, "status": "failed", "error": "read file delivery status"})
		return
	}
	doneJSON(job, delivery)
}

func handleResume(job periodic.Job, store *statusStore, manager *taskManager, c config) {
	var req resumeRequest
	if strings.TrimSpace(job.Args) != "" {
		if err := parseArgs(job, &req); err != nil {
			failJSON(job, "invalid resume request")
			return
		}
	}
	if strings.TrimSpace(req.RequestID) == "" {
		req.RequestID = job.Name
	} else if req.RequestID != job.Name {
		failJSON(job, "request_id must match job name")
		return
	}
	if !validID(req.RequestID) {
		failJSON(job, "invalid request_id")
		return
	}
	svc := service{store, manager, c}
	v, err := svc.resume(req)
	if err != nil {
		status := v.Status
		switch {
		case errors.Is(err, os.ErrNotExist):
			status = "not_found"
			err = errors.New("request not found")
		case errors.Is(err, errSession):
			status = "conflict"
			err = errors.New("Codex session ID is missing")
		case errors.Is(err, errConflict):
			err = errors.New("request is not resumable")
		case status == "":
			status = "failed"
		}
		doneJSON(job, map[string]any{"request_id": req.RequestID, "status": status, "error": err.Error()})
		return
	}
	if v.Status == "failed" {
		doneJSON(job, map[string]any{"request_id": req.RequestID, "status": v.Status, "error": v.Error})
		return
	}
	doneJSON(job, map[string]any{"request_id": req.RequestID, "status": v.Status})
}

func handleTerminate(job periodic.Job, store *statusStore, manager *taskManager, c config) {
	var req terminateRequest
	if strings.TrimSpace(job.Args) != "" {
		if err := parseArgs(job, &req); err != nil {
			failJSON(job, "invalid terminate request")
			return
		}
	}
	if strings.TrimSpace(req.RequestID) == "" {
		req.RequestID = job.Name
	} else if req.RequestID != job.Name {
		failJSON(job, "request_id must match job name")
		return
	}
	if !validID(req.RequestID) {
		failJSON(job, "invalid request_id")
		return
	}
	svc := service{store, manager, c}
	v, err := svc.terminate(req.RequestID)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			doneJSON(job, map[string]any{"request_id": req.RequestID, "status": "not_found", "error": "request not found"})
			return
		}
		if v.Status == "terminated" {
			doneJSON(job, map[string]any{"request_id": req.RequestID, "status": v.Status, "error": err.Error()})
			return
		}
		doneJSON(job, map[string]any{"request_id": req.RequestID, "status": "failed", "error": err.Error()})
		return
	}
	doneJSON(job, map[string]any{"request_id": req.RequestID, "status": v.Status, "error": v.Error})
}

func handleCleanup(job periodic.Job, store *statusStore, c config) {
	var req statusRequest
	if strings.TrimSpace(job.Args) != "" {
		if err := parseArgs(job, &req); err != nil {
			log.Printf("event=skill2api_cleanup result=invalid_args")
			failJSON(job, "invalid cleanup request")
			return
		}
	}
	if strings.TrimSpace(req.RequestID) == "" {
		req.RequestID = job.Name
	} else if req.RequestID != job.Name {
		log.Printf("event=skill2api_cleanup result=invalid_args")
		failJSON(job, "request_id must match job name")
		return
	}
	if !validID(req.RequestID) {
		log.Printf("event=skill2api_cleanup request_id=%s result=invalid_args", req.RequestID)
		failJSON(job, "invalid request_id")
		return
	}
	now := time.Now().UTC()
	result := store.cleanup(c, req.RequestID, now)
	if delay, reschedule := cleanupRescheduleDelay(result, now); reschedule {
		if err := job.SchedLater(delay); err != nil {
			log.Printf("event=skill2api_cleanup request_id=%s result=reschedule_failed error=%q", req.RequestID, err)
			failJSON(job, "cleanup reschedule failed: "+err.Error())
		}
		return
	}
	log.Printf("event=skill2api_cleanup request_id=%s result=%s", req.RequestID, result.Status)
	doneJSON(job, result)
}

func addWorkerFunc(worker *periodic.Worker, function string, handler func(periodic.Job)) error {
	if err := worker.AddFunc(function, handler); err != nil {
		log.Printf("event=skill2api_register function=%s result=failed error=%q", function, err)
		return err
	}
	log.Printf("event=skill2api_register function=%s result=registered", function)
	return nil
}

func registeredFunctionNames(c config) []string {
	if c.Mode == "http" {
		return []string{nodeFunctionName(c, cleanupFunc)}
	}
	return []string{
		withPrefix(c.TaskPrefix, generateFunc),
		nodeFunctionName(c, statusFunc),
		nodeFunctionName(c, fileFunc),
		nodeFunctionName(c, fileDeliveryFunc),
		nodeFunctionName(c, fileDeliveryStatusFunc),
		nodeFunctionName(c, resumeFunc),
		nodeFunctionName(c, terminateFunc),
		nodeFunctionName(c, cleanupFunc),
	}
}

func registerWorkerFuncs(worker *periodic.Worker, store *statusStore, manager *taskManager, c config) error {
	functions := registeredFunctionNames(c)
	cleanup := func(job periodic.Job) { handleCleanup(job, store, c) }
	if c.Mode == "http" {
		return addWorkerFunc(worker, functions[0], cleanup)
	}
	if err := addWorkerFunc(worker, functions[0], func(job periodic.Job) { handleGenerate(job, store, manager, c) }); err != nil {
		return err
	}
	if err := addWorkerFunc(worker, functions[1], func(job periodic.Job) { handleStatus(job, store, c) }); err != nil {
		return err
	}
	if err := addWorkerFunc(worker, functions[2], func(job periodic.Job) { handleFile(job, store, c) }); err != nil {
		return err
	}
	if err := addWorkerFunc(worker, functions[3], func(job periodic.Job) { handleFileDelivery(job, store, c) }); err != nil {
		return err
	}
	if err := addWorkerFunc(worker, functions[4], func(job periodic.Job) { handleFileDeliveryStatus(job, store) }); err != nil {
		return err
	}
	if err := addWorkerFunc(worker, functions[5], func(job periodic.Job) { handleResume(job, store, manager, c) }); err != nil {
		return err
	}
	if err := addWorkerFunc(worker, functions[6], func(job periodic.Job) { handleTerminate(job, store, manager, c) }); err != nil {
		return err
	}
	return addWorkerFunc(worker, functions[7], cleanup)
}
