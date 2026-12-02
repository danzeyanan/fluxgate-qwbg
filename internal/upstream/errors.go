package upstream

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/danzeyanan/fluxgate-qwbg/internal/store"
)

var (
	reQuota = regexp.MustCompile(`(?i)quota[_ .-]*(?:exceed|exhaust)|insufficient[_ .-]*(?:quota|balance|credit)|credit[s]?[_ .-]*(?:exhaust|insufficient)|额度(?:已)?(?:用尽|耗尽|不足)|积分(?:已)?(?:耗尽|用完|不足)`)
	reAuth  = regexp.MustCompile(`(?i)invalid[_ .-]*(?:grant|token)|(?:refresh[_ .-]*token).*(?:invalid|expired|revoked)|unauthorized|登录.*(?:失效|过期)`)
)

type ProviderError struct {
	Message string
	Status  int
	Code    string
}

func (e *ProviderError) Error() string {
	return e.Message
}

func NewError(status int, code, msg string) *ProviderError {
	if status <= 0 {
		status = 502
	}
	if code == "" {
		code = "upstream_error"
	}
	return &ProviderError{
		Message: store.Redact(msg),
		Status:  status,
		Code:    code,
	}
}

func ParseUpstreamError(value any, httpStatus int) *ProviderError {
	current := toObject(value)
	outerStatus := httpStatus

	for range 6 {
		m, ok := current.(map[string]any)
		if !ok || m == nil {
			break
		}
		if _, hasChoices := m["choices"].([]any); hasChoices {
			return nil
		}
		if sc := toInt(m["statusCodeValue"]); sc >= 400 {
			outerStatus = sc
		}
		if body, exists := m["body"]; exists && body != nil {
			current = toObject(body)
			continue
		}
		if errObj, exists := m["error"]; exists && errObj != nil {
			current = toObject(errObj)
			continue
		}

		codeStr := firstNonEmpty(m["code"], m["errorCode"], m["status_code"])
		msgStr := firstNonEmpty(m["message"], m["msg"], m["errorMessage"], m["error_message"])
		combined := strings.TrimSpace(codeStr + " " + msgStr)
		codeNum, _ := strconv.Atoi(codeStr)

		if outerStatus == 429 || codeNum == 429 || reQuota.MatchString(combined) {
			if msgStr == "" {
				msgStr = "千问办公积分已用尽或当前模型请求受限"
			}
			return NewError(429, "insufficient_quota", msgStr)
		}
		if outerStatus == 401 || codeNum == 401 || reAuth.MatchString(combined) {
			if msgStr == "" {
				msgStr = "登录状态已失效，请重新扫码授权"
			}
			return NewError(401, "authentication_error", msgStr)
		}

		okCodes := []string{"ok", "0", "200", "success", "SUCCESS"}
		if outerStatus >= 400 || codeNum >= 400 || (codeStr != "" && !slices.Contains(okCodes, codeStr)) {
			status := 502
			allowed := []int{400, 403, 408, 409, 422, 425, 500, 502, 503, 504}
			if slices.Contains(allowed, outerStatus) {
				status = outerStatus
			} else if codeNum >= 400 && codeNum < 600 {
				status = codeNum
			}
			msg := msgStr
			if msg == "" {
				msg = codeStr
			}
			if msg == "" {
				msg = fmt.Sprintf("上游请求失败 (HTTP %d)", outerStatus)
			}
			return NewError(status, "upstream_error", msg)
		}
		if outerStatus >= 400 {
			return NewError(outerStatus, "upstream_error", fmt.Sprintf("上游返回 HTTP %d", outerStatus))
		}
		return nil
	}

	if outerStatus >= 400 {
		return NewError(outerStatus, "upstream_error", fmt.Sprintf("上游返回 HTTP %d", outerStatus))
	}
	return nil
}

func toObject(v any) any {
	switch val := v.(type) {
	case string:
		var parsed any
		if json.Unmarshal([]byte(val), &parsed) == nil {
			return parsed
		}
		return map[string]any{"message": val}
	case []byte:
		var parsed any
		if json.Unmarshal(val, &parsed) == nil {
			return parsed
		}
		return map[string]any{"message": string(val)}
	default:
		return v
	}
}

func firstNonEmpty(vals ...any) string {
	for _, v := range vals {
		if v == nil {
			continue
		}
		s := strings.TrimSpace(fmt.Sprint(v))
		if s != "" && s != "<nil>" {
			return s
		}
	}
	return ""
}

func toInt(v any) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	case string:
		i, _ := strconv.Atoi(n)
		return i
	default:
		return 0
	}
}
