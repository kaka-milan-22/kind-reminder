package api

import (
	"errors"
	"net/http"

	cronx "crontab-reminder/internal/cron"
	"crontab-reminder/internal/model"
	"crontab-reminder/internal/pipeline"

	"github.com/google/uuid"
)

type sendRequest struct {
	Timezone string        `json:"timezone"`
	Steps    []stepRequest `json:"steps"`
}

type sendResponse struct {
	ExecutionID string                `json:"execution_id"`
	Status      string                `json:"status"`
	Steps       []model.ExecutionStep `json:"steps"`
}

func (s *Server) sendHandler(w http.ResponseWriter, r *http.Request) {
	var req sendRequest
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if err := cronx.ValidateTimezone(req.Timezone); err != nil {
		writeErr(w, http.StatusBadRequest, errors.New("invalid timezone"))
		return
	}
	steps := stepsFromRequest(req.Steps)
	if err := pipeline.Validate(steps); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if !s.reserveExecution(w) {
		return
	}
	defer func() { <-s.manualSlots }()
	run := model.RunContext{ExecutionID: uuid.NewString(), JobID: "__adhoc__", Timezone: req.Timezone}
	ok, err := s.store.InsertRunningExecution(r.Context(), run.ExecutionID, run.JobID, nil, model.TriggerTypeAdhoc, "", "")
	if err != nil || !ok {
		writeErr(w, http.StatusInternalServerError, errors.New("cannot create execution"))
		return
	}
	result, err := s.pipeline.Run(r.Context(), run, steps)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, sendResponse{ExecutionID: result.ID, Status: string(result.Status), Steps: result.Steps})
}
