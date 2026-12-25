package router

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
)

const (
	errTypeInvalidRequest = "invalid_request_error"
	errTypeServer         = "server_error"

	codeModelNotFound   = "model_not_found"
	codeModelAmbiguous  = "model_ambiguous"
	codeModelRequired   = "model_required"
	codeModelInvalid    = "invalid_model"
	codeNotReady        = "router_not_ready"
	codeInvalidJSON     = "invalid_json"
	codeBodyTooLarge    = "request_too_large"
	codeBodyTimeout     = "request_timeout"
	codeNoReadyEndpoint = "model_unavailable"
	codeUpstream        = "upstream_error"
	codeTooManyPending  = "model_overloaded"
	codeHeldBytesFull   = "router_overloaded"

	// paramModel is the request field that errors about the model refer to.
	paramModel = "model"
)

var (
	errModelMissing = errors.New("request body has no model field")
	errModelType    = errors.New("model field is not a string")
)

type apiError struct {
	Message string  `json:"message"`
	Type    string  `json:"type"`
	Param   *string `json:"param"`
	Code    *string `json:"code"`
}

type errorResponse struct {
	Error apiError `json:"error"`
}

type modelObject struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	Created int64  `json:"created"`
	OwnedBy string `json:"owned_by"`
}

type modelList struct {
	Object string        `json:"object"`
	Data   []modelObject `json:"data"`
}

// parseModel returns the model field of an OpenAI request body.
func parseModel(body []byte) (string, error) {
	var req struct {
		Model json.RawMessage `json:"model"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return "", fmt.Errorf("decode request body: %w", err)
	}
	if len(req.Model) == 0 || string(req.Model) == "null" {
		return "", errModelMissing
	}
	var model string
	if err := json.Unmarshal(req.Model, &model); err != nil {
		return "", errModelType
	}
	if model == "" {
		return "", errModelMissing
	}
	return model, nil
}

// replaceModel sets the model field of an OpenAI request body. Other fields
// are kept as raw JSON, so only their order may change.
func replaceModel(body []byte, model string) ([]byte, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return nil, fmt.Errorf("decode request body: %w", err)
	}
	raw, err := json.Marshal(model)
	if err != nil {
		return nil, fmt.Errorf("encode model: %w", err)
	}
	fields["model"] = raw
	out, err := json.Marshal(fields)
	if err != nil {
		return nil, fmt.Errorf("encode request body: %w", err)
	}
	return out, nil
}

func writeJSON(w http.ResponseWriter, status int, v any) error {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	return json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg, param, code string) error {
	e := apiError{Message: msg, Type: errTypeInvalidRequest}
	if status >= http.StatusInternalServerError {
		e.Type = errTypeServer
	}
	if param != "" {
		e.Param = &param
	}
	if code != "" {
		e.Code = &code
	}
	return writeJSON(w, status, errorResponse{Error: e})
}
