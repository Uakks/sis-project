package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"

	"github.com/Uakks/sis-project/internal/service"
	"github.com/Uakks/sis-project/internal/task"
)

const maxBodyBytes = 64 << 10

type api struct {
	tasks *service.Service
}

type taskResponse struct {
	ID     int          `json:"id"`
	Status task.Status  `json:"status"`
	Result *task.Result `json:"result,omitempty"`
	Error  string       `json:"error,omitempty"`
}

// New returns the HTTP routes for the task service.
func New(tasks *service.Service) http.Handler {
	a := api{tasks: tasks}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /tasks", a.createTask)
	mux.HandleFunc("GET /tasks/{id}", a.getTask)
	return mux
}

func (a api) createTask(w http.ResponseWriter, r *http.Request) {
	password, err := decodePassword(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err != nil {
		var limit *http.MaxBytesError
		if errors.As(err, &limit) {
			writeError(w, http.StatusRequestEntityTooLarge, "request body exceeds 64 KiB")
			return
		}
		writeError(w, http.StatusBadRequest, "request body must contain a single JSON object with a password field")
		return
	}

	created, err := a.tasks.CreateAndSubmitTask(r.Context(), password)
	if err != nil {
		switch {
		case errors.Is(err, service.ErrInvalidPassword):
			writeError(w, http.StatusBadRequest, service.ErrInvalidPassword.Error())
		case errors.Is(err, service.ErrQueueFull):
			writeError(w, http.StatusServiceUnavailable, "task queue is full")
		case errors.Is(err, service.ErrStopped), errors.Is(err, service.ErrNotStarted):
			writeError(w, http.StatusServiceUnavailable, "worker pool is unavailable")
		case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
			writeError(w, http.StatusRequestTimeout, err.Error())
		default:
			writeError(w, http.StatusInternalServerError, "could not submit task")
		}
		return
	}

	w.Header().Set("Location", "/tasks/"+strconv.Itoa(created.ID))
	writeJSON(w, http.StatusAccepted, taskResponse{ID: created.ID, Status: created.Status})
}

func decodePassword(body io.Reader) (string, error) {
	decoder := json.NewDecoder(body)
	decoder.DisallowUnknownFields()
	var input *struct {
		Password string `json:"password"`
	}
	if err := decoder.Decode(&input); err != nil {
		return "", err
	}
	var extra json.RawMessage
	err := decoder.Decode(&extra)
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	if err == nil || input == nil {
		return "", errors.New("expected a single JSON object")
	}
	return input.Password, nil
}

func (a api) getTask(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil || id <= 0 {
		writeError(w, http.StatusBadRequest, "task ID must be a positive integer")
		return
	}
	item, err := a.tasks.GetTask(id)
	if err != nil {
		writeError(w, http.StatusNotFound, "task not found")
		return
	}
	writeJSON(w, http.StatusOK, taskResponse{
		ID:     item.ID,
		Status: item.Status,
		Result: item.Result,
		Error:  item.Error,
	})
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}
