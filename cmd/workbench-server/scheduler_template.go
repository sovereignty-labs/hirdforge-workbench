// P13 (D44) pure scheduling helpers:
//   - scheduleSpec validation & normalization (interval, fixed_time, webhook)
//   - next-run wall-clock & interval computation
//   - constant-time HMAC-SHA256 webhook signature verification
//   - single-pass safe webhook prompt template engine with credential redaction
package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
)

const (
	schedMinIntervalMsDefault = 60_000 // 1 minute (D44 §1.1)
	schedWebhookBodyClipBytes = 32 * 1024
	// schedMaxFixedTimes caps the daily times a fixed_time schedule may carry
	// (one round per entry; a sensible ceiling for multiple daily rounds).
	schedMaxFixedTimes = 12
)

// webhookSignatureSpec is the incoming webhook signature configuration.
// SecretRef is consumed once on create/update and stripped before SQLite
// serialization; raw Secret is rejected loudly (D44 §7.4).
type webhookSignatureSpec struct {
	Header    string `json:"header"`
	Encoding  string `json:"encoding"` // hex | base64
	Prefix    string `json:"prefix,omitempty"`
	SecretRef string `json:"secretRef,omitempty"`
	// Secret is intentionally parsed ONLY so we can refuse raw plaintext
	// credentials loudly per D15 / D44 §7.4.
	Secret string `json:"secret,omitempty"`
}

// scheduleSpec is the normalized schedule configuration.
type scheduleSpec struct {
	Type    string `json:"type"`
	EveryMs int64  `json:"everyMs,omitempty"`
	// TimeOfDay always holds the first (earliest) daily time of TimesOfDay for
	// backward compatibility with pre-multi-time rows and readers.
	TimeOfDay string `json:"timeOfDay,omitempty"`
	// TimesOfDay carries every daily time of a fixed_time schedule
	// (normalized: strict HH:MM, sorted, deduped, 1..schedMaxFixedTimes).
	TimesOfDay            []string              `json:"timesOfDay,omitempty"`
	Weekdays              []int                 `json:"weekdays,omitempty"`
	Timezone              string                `json:"timezone,omitempty"`
	MaxDeliveryAgeMinutes int                   `json:"maxDeliveryAgeMinutes,omitempty"`
	Signature             *webhookSignatureSpec `json:"signature,omitempty"`
	// ClearSignature is true when the caller explicitly passes `"signature": null`
	// on update to remove signature verification.
	ClearSignature bool `json:"-"`
}

// parseScheduleSpec decodes and validates a schedule spec supplied as either a
// JSON object (map/raw JSON) or a JSON string (compatibility for models that
// stringify nested tool arguments).
func parseScheduleSpec(raw any, minIntervalMs int64) (scheduleSpec, error) {
	if minIntervalMs <= 0 {
		minIntervalMs = schedMinIntervalMsDefault
	}
	var rawBytes []byte
	switch v := raw.(type) {
	case nil:
		return scheduleSpec{}, errInvalid("schedule is required")
	case string:
		s := strings.TrimSpace(v)
		if s == "" {
			return scheduleSpec{}, errInvalid("schedule is required")
		}
		rawBytes = []byte(s)
	case json.RawMessage:
		rawBytes = v
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return scheduleSpec{}, errInvalid("invalid schedule: " + err.Error())
		}
		rawBytes = b
	}

	// Inspect raw map to detect explicit `"signature": null` and snake_case aliases.
	var rawMap map[string]json.RawMessage
	if err := json.Unmarshal(rawBytes, &rawMap); err != nil {
		return scheduleSpec{}, errInvalid("schedule must be a JSON object: " + err.Error())
	}

	var spec scheduleSpec
	if err := json.Unmarshal(rawBytes, &spec); err != nil {
		return scheduleSpec{}, errInvalid("invalid schedule: " + err.Error())
	}
	// Accept common snake_case aliases gracefully.
	if spec.EveryMs == 0 {
		if b, ok := rawMap["every_ms"]; ok {
			_ = json.Unmarshal(b, &spec.EveryMs)
		}
	}
	if spec.TimeOfDay == "" {
		if b, ok := rawMap["time_of_day"]; ok {
			_ = json.Unmarshal(b, &spec.TimeOfDay)
		}
	}
	if spec.TimesOfDay == nil {
		if b, ok := rawMap["times_of_day"]; ok {
			_ = json.Unmarshal(b, &spec.TimesOfDay)
		}
	}
	if spec.MaxDeliveryAgeMinutes == 0 {
		if b, ok := rawMap["max_delivery_age_minutes"]; ok {
			_ = json.Unmarshal(b, &spec.MaxDeliveryAgeMinutes)
		}
	}
	if sigRaw, hasSig := rawMap["signature"]; hasSig {
		trimmed := strings.TrimSpace(string(sigRaw))
		if trimmed == "null" {
			spec.ClearSignature = true
			spec.Signature = nil
		} else if spec.Signature != nil && spec.Signature.SecretRef == "" {
			var sigMap map[string]any
			if json.Unmarshal(sigRaw, &sigMap) == nil {
				if sr, ok := sigMap["secret_ref"].(string); ok && strings.TrimSpace(sr) != "" {
					spec.Signature.SecretRef = strings.TrimSpace(sr)
				}
			}
		}
	}

	spec.Type = strings.TrimSpace(spec.Type)
	switch spec.Type {
	case storepkg.ScheduleTypeInterval:
		if spec.EveryMs < minIntervalMs {
			return scheduleSpec{}, errInvalid(fmt.Sprintf("interval schedule requires everyMs >= %d", minIntervalMs))
		}
		spec.TimeOfDay = ""
		spec.TimesOfDay = nil
		spec.Weekdays = nil
		spec.Timezone = ""
		spec.Signature = nil
	case storepkg.ScheduleTypeFixedTime:
		times, err := normalizeFixedTimes(spec.TimeOfDay, spec.TimesOfDay)
		if err != nil {
			return scheduleSpec{}, err
		}
		spec.TimesOfDay = times
		spec.TimeOfDay = times[0]
		if len(spec.Weekdays) > 0 {
			seen := map[int]bool{}
			var norm []int
			for _, d := range spec.Weekdays {
				if d < 0 || d > 6 {
					return scheduleSpec{}, errInvalid(fmt.Sprintf("fixed_time weekday %d out of range 0..6", d))
				}
				if !seen[d] {
					seen[d] = true
					norm = append(norm, d)
				}
			}
			sort.Ints(norm)
			spec.Weekdays = norm
		}
		if strings.TrimSpace(spec.Timezone) != "" {
			spec.Timezone = strings.TrimSpace(spec.Timezone)
			if _, err := time.LoadLocation(spec.Timezone); err != nil {
				return scheduleSpec{}, errInvalid("invalid IANA timezone " + spec.Timezone + ": " + err.Error())
			}
		}
		spec.EveryMs = 0
		spec.Signature = nil
	case storepkg.ScheduleTypeWebhook:
		if spec.MaxDeliveryAgeMinutes < 0 || spec.MaxDeliveryAgeMinutes > 1440 {
			return scheduleSpec{}, errInvalid("webhook maxDeliveryAgeMinutes must be between 1 and 1440")
		}
		if spec.Signature != nil {
			if strings.TrimSpace(spec.Signature.Secret) != "" {
				return scheduleSpec{}, errInvalid("raw signature.secret is refused (D15): call request_secret first and pass signature.secretRef")
			}
			spec.Signature.Header = strings.TrimSpace(spec.Signature.Header)
			spec.Signature.Encoding = strings.ToLower(strings.TrimSpace(spec.Signature.Encoding))
			spec.Signature.SecretRef = strings.TrimSpace(spec.Signature.SecretRef)
			if spec.Signature.Header == "" {
				return scheduleSpec{}, errInvalid("webhook signature.header is required")
			}
			if spec.Signature.Encoding == "" {
				spec.Signature.Encoding = "hex"
			}
			if spec.Signature.Encoding != "hex" && spec.Signature.Encoding != "base64" {
				return scheduleSpec{}, errInvalid("webhook signature.encoding must be hex or base64")
			}
		}
		spec.EveryMs = 0
		spec.TimeOfDay = ""
		spec.TimesOfDay = nil
		spec.Weekdays = nil
		spec.Timezone = ""
	default:
		return scheduleSpec{}, errInvalid("schedule.type must be interval, fixed_time, or webhook")
	}

	return spec, nil
}

// normalizeFixedTimes merges timeOfDay and timesOfDay into one canonical list:
// every entry must be strict 24-hour "HH:MM" (00:00..23:59), duplicates
// collapse, and the result is sorted chronologically. When both forms are
// present every value is kept. At least one time and at most
// schedMaxFixedTimes are enforced.
func normalizeFixedTimes(single string, list []string) ([]string, error) {
	merged := make([]string, 0, len(list)+1)
	if s := strings.TrimSpace(single); s != "" {
		merged = append(merged, s)
	}
	merged = append(merged, list...)
	if len(merged) == 0 {
		return nil, errInvalid("fixed_time requires timeOfDay (or timesOfDay)")
	}
	seen := map[string]bool{}
	norm := make([]string, 0, len(merged))
	for _, raw := range merged {
		t := strings.TrimSpace(raw)
		if _, _, err := parseTimeOfDay(t); err != nil {
			return nil, err
		}
		if !seen[t] {
			seen[t] = true
			norm = append(norm, t)
		}
	}
	if len(norm) > schedMaxFixedTimes {
		return nil, errInvalid(fmt.Sprintf("fixed_time allows at most %d daily times", schedMaxFixedTimes))
	}
	sort.Strings(norm)
	return norm, nil
}

// normalizedScheduleJSON returns the sanitized JSON stored in scheduled_tasks.schedule_json
// (guaranteed never to contain secretRef or raw secret bytes).
func normalizedScheduleJSON(spec scheduleSpec) string {
	sanitized := spec
	if sanitized.Signature != nil {
		cp := *sanitized.Signature
		cp.SecretRef = ""
		cp.Secret = ""
		sanitized.Signature = &cp
	}
	b, _ := json.Marshal(sanitized)
	return string(b)
}

func parseTimeOfDay(s string) (int, int, error) {
	s = strings.TrimSpace(s)
	parts := strings.Split(s, ":")
	if len(parts) != 2 || len(parts[0]) != 2 || len(parts[1]) != 2 {
		return 0, 0, errInvalid("fixed_time timeOfDay must be HH:MM (24-hour)")
	}
	h, err1 := strconv.Atoi(parts[0])
	m, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil || h < 0 || h > 23 || m < 0 || m > 59 {
		return 0, 0, errInvalid("fixed_time timeOfDay must be valid HH:MM (00:00..23:59)")
	}
	return h, m, nil
}

// computeNextRun computes the earliest run timestamp strictly after `after`.
// Returns zero time for webhook schedules.
func computeNextRun(spec scheduleSpec, after time.Time) (time.Time, error) {
	switch spec.Type {
	case storepkg.ScheduleTypeWebhook:
		return time.Time{}, nil
	case storepkg.ScheduleTypeInterval:
		if spec.EveryMs <= 0 {
			return time.Time{}, errInvalid("interval everyMs must be positive")
		}
		// Truncate to seconds because store timestamps use RFC3339 seconds;
		// ensure strictly > after.
		next := after.UTC().Add(time.Duration(spec.EveryMs) * time.Millisecond)
		if !next.After(after.UTC()) {
			next = after.UTC().Add(time.Second)
		}
		return next.UTC(), nil
	case storepkg.ScheduleTypeFixedTime:
		times := spec.TimesOfDay
		if len(times) == 0 && strings.TrimSpace(spec.TimeOfDay) != "" {
			times = []string{spec.TimeOfDay}
		}
		parsed := make([][2]int, 0, len(times))
		for _, t := range times {
			hour, minute, err := parseTimeOfDay(t)
			if err != nil {
				return time.Time{}, err
			}
			parsed = append(parsed, [2]int{hour, minute})
		}
		if len(parsed) == 0 {
			return time.Time{}, errInvalid("fixed_time requires at least one daily time")
		}
		loc := time.Local
		var err error
		if spec.Timezone != "" {
			loc, err = time.LoadLocation(spec.Timezone)
			if err != nil {
				return time.Time{}, err
			}
		}
		allowed := map[time.Weekday]bool{}
		if len(spec.Weekdays) == 0 {
			for d := time.Sunday; d <= time.Saturday; d++ {
				allowed[d] = true
			}
		} else {
			for _, d := range spec.Weekdays {
				allowed[time.Weekday(d)] = true
			}
		}
		refLocal := after.In(loc)
		y, mo, day := refLocal.Date()
		var best time.Time
		for offset := 0; offset <= 8; offset++ {
			candDay := time.Date(y, mo, day+offset, 0, 0, 0, 0, loc)
			if !allowed[candDay.Weekday()] {
				continue
			}
			for _, hm := range parsed {
				cand := time.Date(y, mo, day+offset, hm[0], hm[1], 0, 0, loc)
				if cand.After(refLocal) && (best.IsZero() || cand.Before(best)) {
					best = cand
				}
			}
		}
		if !best.IsZero() {
			return best.UTC(), nil
		}
		return time.Time{}, errInternal("could not compute next fixed_time slot")
	default:
		return time.Time{}, errInvalid("unknown schedule type: " + spec.Type)
	}
}

// verifyWebhookHMAC checks an inbound webhook HMAC-SHA256 signature using
// constant-time hmac.Equal over decoded digest bytes.
func verifyWebhookHMAC(secret string, body []byte, headerVal, prefix, encoding string) bool {
	if secret == "" || headerVal == "" {
		return false
	}
	rawSig := strings.TrimSpace(headerVal)
	if prefix != "" {
		if !strings.HasPrefix(rawSig, prefix) {
			return false
		}
		rawSig = strings.TrimPrefix(rawSig, prefix)
	}
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(body)
	expected := mac.Sum(nil)

	var got []byte
	var err error
	switch strings.ToLower(encoding) {
	case "base64":
		got, err = base64.StdEncoding.DecodeString(rawSig)
		if err != nil {
			got, err = base64.RawStdEncoding.DecodeString(rawSig)
		}
	default: // hex
		got, err = hex.DecodeString(rawSig)
	}
	if err != nil || len(got) != len(expected) {
		return false
	}
	return hmac.Equal(got, expected)
}

type webhookTemplateContext struct {
	Method          string
	Path            string
	Query           url.Values
	Headers         http.Header
	Body            []byte
	SignatureHeader string
}

func isSensitiveWebhookHeader(name, sigHeader string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	if lower == "" {
		return false
	}
	if sigHeader != "" && lower == strings.ToLower(strings.TrimSpace(sigHeader)) {
		return true
	}
	switch lower {
	case "authorization", "proxy-authorization", "cookie", "set-cookie", "x-api-key":
		return true
	}
	return strings.Contains(lower, "token") ||
		strings.Contains(lower, "secret") ||
		strings.Contains(lower, "auth")
}

func redactedHeadersMap(h http.Header, sigHeader string) map[string]string {
	out := make(map[string]string, len(h))
	for k, vals := range h {
		lk := strings.ToLower(k)
		if isSensitiveWebhookHeader(k, sigHeader) {
			out[lk] = "[redacted]"
		} else {
			out[lk] = strings.Join(vals, ", ")
		}
	}
	return out
}

func clipWebhookBody(body []byte) string {
	if len(body) <= schedWebhookBodyClipBytes {
		return string(body)
	}
	return string(body[:schedWebhookBodyClipBytes]) + "...[truncated]"
}

// renderWebhookPrompt performs strictly single-pass literal substitution of
// {{body.path}}, {{headers.name}}, {{query.name}}, {{body}}, and {{request}}.
// Substituted values are never re-expanded, preventing template injection.
func renderWebhookPrompt(tmpl string, ctx webhookTemplateContext) string {
	var parsedBody any
	bodyParsed := false
	getParsedBody := func() any {
		if !bodyParsed {
			bodyParsed = true
			if len(ctx.Body) > 0 {
				_ = json.Unmarshal(ctx.Body, &parsedBody)
			}
		}
		return parsedBody
	}
	headers := redactedHeadersMap(ctx.Headers, ctx.SignatureHeader)

	var out strings.Builder
	out.Grow(len(tmpl))
	for i := 0; i < len(tmpl); {
		openIdx := strings.Index(tmpl[i:], "{{")
		if openIdx < 0 {
			out.WriteString(tmpl[i:])
			break
		}
		out.WriteString(tmpl[i : i+openIdx])
		exprStart := i + openIdx + 2
		closeIdx := strings.Index(tmpl[exprStart:], "}}")
		if closeIdx < 0 {
			out.WriteString(tmpl[i+openIdx:])
			break
		}
		expr := strings.TrimSpace(tmpl[exprStart : exprStart+closeIdx])
		val, matched := resolveWebhookPlaceholder(expr, ctx, headers, getParsedBody)
		if matched {
			out.WriteString(val)
		} else {
			// Leave unrecognized {{...}} untouched literally.
			out.WriteString(tmpl[i+openIdx : exprStart+closeIdx+2])
		}
		i = exprStart + closeIdx + 2
	}
	return out.String()
}

func resolveWebhookPlaceholder(expr string, ctx webhookTemplateContext, headers map[string]string, getBody func() any) (string, bool) {
	switch {
	case expr == "body":
		return clipWebhookBody(ctx.Body), true
	case expr == "request":
		qMap := make(map[string]string, len(ctx.Query))
		for k, vals := range ctx.Query {
			qMap[k] = strings.Join(vals, ",")
		}
		summary := map[string]any{
			"method":  ctx.Method,
			"path":    ctx.Path,
			"query":   qMap,
			"headers": headers,
			"body":    clipWebhookBody(ctx.Body),
		}
		b, _ := json.Marshal(summary)
		return string(b), true
	case strings.HasPrefix(expr, "body."):
		path := strings.TrimPrefix(expr, "body.")
		return lookupJSONPath(getBody(), path), true
	case strings.HasPrefix(expr, "headers."):
		name := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(expr, "headers.")))
		if isSensitiveWebhookHeader(name, ctx.SignatureHeader) {
			if _, exists := headers[name]; exists {
				return "[redacted]", true
			}
			return "", true
		}
		return headers[name], true
	case strings.HasPrefix(expr, "query."):
		name := strings.TrimPrefix(expr, "query.")
		return ctx.Query.Get(name), true
	default:
		return "", false
	}
}

func lookupJSONPath(root any, path string) string {
	if root == nil || path == "" {
		return ""
	}
	cur := root
	for _, seg := range strings.Split(path, ".") {
		switch node := cur.(type) {
		case map[string]any:
			v, ok := node[seg]
			if !ok {
				return ""
			}
			cur = v
		case []any:
			idx, err := strconv.Atoi(seg)
			if err != nil || idx < 0 || idx >= len(node) {
				return ""
			}
			cur = node[idx]
		default:
			return ""
		}
	}
	if cur == nil {
		return ""
	}
	switch v := cur.(type) {
	case string:
		return v
	case bool:
		return strconv.FormatBool(v)
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return ""
		}
		return string(b)
	}
}
