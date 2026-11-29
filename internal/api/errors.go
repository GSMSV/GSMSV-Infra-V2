package api

import "net/http"

// codeStatus는 규약 5.3의 오류 code 표다. code를 더할 때는 계약의 표에 먼저 더한다.
var codeStatus = map[string]int{
	"INVALID_REQUEST":         http.StatusBadRequest,
	"INVALID_RESOURCE_ID":     http.StatusBadRequest,
	"UNAUTHENTICATED":         http.StatusUnauthorized,
	"RESOURCE_NOT_FOUND":      http.StatusNotFound,
	"JOB_NOT_FOUND":           http.StatusNotFound,
	"ALREADY_EXISTS":          http.StatusConflict,
	"VMID_TAKEN":              http.StatusConflict,
	"PORT_TAKEN":              http.StatusConflict,
	"INVALID_STATE":           http.StatusConflict,
	"IDEMPOTENCY_KEY_REUSED":  http.StatusUnprocessableEntity,
	"NODE_CAPACITY":           http.StatusUnprocessableEntity,
	"TEMPLATE_NOT_FOUND":      http.StatusUnprocessableEntity,
	"DISK_SHRINK_NOT_ALLOWED": http.StatusUnprocessableEntity,
	"INTERNAL":                http.StatusInternalServerError,
	"UPSTREAM_UNAVAILABLE":    http.StatusServiceUnavailable,
	"UPSTREAM_TIMEOUT":        http.StatusGatewayTimeout,
}

type errorBody struct {
	Code      string         `json:"code"`
	Retryable bool           `json:"retryable"`
	Details   map[string]any `json:"details,omitempty"`
	RequestID string         `json:"request_id"`
}

// writeError는 InternalError 본문으로 답한다. 상태와 retryable은 code 표에서 정해진다.
func writeError(w http.ResponseWriter, r *http.Request, code string, details map[string]any) {
	status := codeStatus[code]
	writeJSON(w, status, errorBody{
		Code: code,
		// 규약 5.2: 그대로 다시 보내도 되는 실패는 503·504뿐이다.
		Retryable: status == http.StatusServiceUnavailable || status == http.StatusGatewayTimeout,
		Details:   details,
		RequestID: requestID(r.Context()),
	})
}

// fieldDetails는 잘못된 입력 하나를 웹 API 오류의 details.fields[](FieldErrorDetail)와 같은 모양으로 담는다 (규약 5.1).
func fieldDetails(field, reason string) map[string]any {
	return map[string]any{"fields": []map[string]string{{"field": field, "reason": reason}}}
}
