package verifier

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"concurrentgo/internal/proxyfetch"
	"howett.net/plist"
)

func Check(ctx context.Context, email, password string, endpoint *proxyfetch.Endpoint, identity Identity, cfg Config) Result {
	cfg = normalizedConfig(cfg)
	started := time.Now()
	if cfg.Mock {
		return mockCheck(email, password, started)
	}
	result := Result{Status: "error", Kind: "protocol", Stage: "init", DiagnosticCode: "protocol_init"}
	client, tr, err := newHTTPClient(endpoint, cfg.Timeout)
	if err != nil {
		result = classifyNetError("init", err)
		result.Latency = time.Since(started)
		return result
	}
	defer tr.CloseIdleConnections()
	srp, err := newSRP(email, password)
	if err != nil {
		result.Detail = "SRP 初始化失败"
		result.DiagnosticCode = "srp_init_failed"
		result.Latency = time.Since(started)
		return result
	}
	cpd, err := buildCPD(identity)
	if err != nil {
		result.Kind = "anisette"
		result.Detail = "设备元数据不完整或格式错误"
		result.DiagnosticCode = "anisette_metadata_invalid"
		result.Latency = time.Since(started)
		return result
	}
	init := map[string]any{"Header": map[string]any{"Version": "1.0.1"}, "Request": map[string]any{"cpd": cpd, "u": email, "A2k": srp.ABytes, "ps": []string{"s2k", "s2k_fo"}, "o": "init"}}
	doc, httpCode, err := postGSA(ctx, client, cfg.GSAURL, init, identity)
	result.HTTP = httpCode
	if err != nil {
		result = classifyNetError("init", err)
		result.HTTP = httpCode
		result.Latency = time.Since(started)
		return result
	}
	response, status, ok := responseStatus(doc)
	if !ok {
		result.Detail = "GSA 返回格式无效"
		result.DiagnosticCode = "gsa_init_response_invalid"
		result.HTTP = httpCode
		result.Latency = time.Since(started)
		return result
	}
	ec, _ := intValue(status["ec"])
	result.AppleEC = &ec
	if ec != 0 {
		verdict, detail := classifyApple(ec, stringAny(status["em"]))
		result.Status = verdict
		result.Detail = detail
		result.Kind = kindFor(verdict)
		result.DiagnosticCode = fmt.Sprintf("apple_ec_%d", ec)
		if verdict == "wrong_password" && ec != 22421 && ec != -22421 {
			result.Status = "error"
			result.Kind = "protocol"
			result.Detail = "初始化阶段尚未提交密码证明，不能判定密码错误"
		}
		result.Latency = time.Since(started)
		return result
	}
	salt, ok1 := bytesAny(response["s"])
	bRaw, ok2 := bytesAny(response["B"])
	iterations, ok3 := intValue(response["i"])
	protocol, ok4 := stringValue(response["sp"])
	challenge, ok5 := response["c"]
	if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 {
		result.Detail = "GSA 挑战字段缺失"
		result.DiagnosticCode = "gsa_challenge_missing"
		result.Latency = time.Since(started)
		return result
	}
	m1, err := srp.processChallenge(salt, bRaw, iterations, protocol)
	if err != nil {
		result.Detail = "SRP 挑战无效"
		result.DiagnosticCode = "srp_challenge_invalid"
		result.Latency = time.Since(started)
		return result
	}
	complete := map[string]any{"Header": map[string]any{"Version": "1.0.1"}, "Request": map[string]any{"cpd": cpd, "u": email, "M1": m1, "c": challenge, "o": "complete"}}
	doc, httpCode, err = postGSA(ctx, client, cfg.GSAURL, complete, identity)
	result.HTTP = httpCode
	result.Stage = "complete"
	if err != nil {
		result = classifyNetError("complete", err)
		result.HTTP = httpCode
		result.Latency = time.Since(started)
		return result
	}
	response, status, ok = responseStatus(doc)
	if !ok {
		result.Detail = "GSA 完成响应格式无效"
		result.DiagnosticCode = "gsa_complete_response_invalid"
		result.Latency = time.Since(started)
		return result
	}
	ec, _ = intValue(status["ec"])
	result.AppleEC = &ec
	if ec == -22025 || ec == -22420 {
		result.Status = "error"
		result.Kind = "protocol"
		result.Detail = "认证未完成，无法确定密码是否错误"
		result.DiagnosticCode = fmt.Sprintf("apple_ec_%d", ec)
		result.Latency = time.Since(started)
		return result
	}
	verdict, detail := classifyApple(ec, stringAny(status["em"]))
	result.Status = verdict
	result.Kind = kindFor(verdict)
	result.Detail = detail
	result.DiagnosticCode = fmt.Sprintf("apple_ec_%d", ec)
	if verdict == "valid" {
		proof, ok := bytesAny(response["M2"])
		if !ok || !srp.verifyM2(proof) {
			result.Status = "error"
			result.Kind = "protocol"
			result.Detail = "缺少或无法验证 GSA 服务器证明"
			result.DiagnosticCode = "gsa_server_proof_invalid"
		} else {
			result.PasswordVerified = true
			if au := strings.TrimSpace(stringAny(status["au"])); au != "" {
				result.Status = "need_2fa"
				result.Detail = "需要双重验证"
			}
		}
	}
	result.Latency = time.Since(started)
	return result
}
func postGSA(ctx context.Context, c *http.Client, u string, payload map[string]any, identity Identity) (map[string]any, int, error) {
	body, e := plist.Marshal(payload, plist.XMLFormat)
	if e != nil {
		return nil, 0, e
	}
	req, e := http.NewRequestWithContext(ctx, "POST", u, bytes.NewReader(body))
	if e != nil {
		return nil, 0, e
	}
	req.Header.Set("Content-Type", "text/x-xml-plist")
	req.Header.Set("Accept", "*/*")
	req.Header.Set("X-MMe-Client-Info", identity["X-Mme-Client-Info"])
	if ua := identity["User-Agent"]; ua != "" {
		req.Header.Set("User-Agent", ua)
	}
	resp, e := c.Do(req)
	if e != nil {
		return nil, 0, e
	}
	defer resp.Body.Close()
	b, e := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if e != nil {
		return nil, resp.StatusCode, e
	}
	if len(b) > maxBody {
		return nil, resp.StatusCode, fmt.Errorf("response too large")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, resp.StatusCode, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	doc, e := plistMap(b)
	return doc, resp.StatusCode, e
}
func responseStatus(doc map[string]any) (map[string]any, map[string]any, bool) {
	r, ok := mapValue(doc["Response"])
	if !ok {
		return nil, nil, false
	}
	s, ok := mapValue(r["Status"])
	if !ok {
		return nil, nil, false
	}
	_, ok = intValue(s["ec"])
	return r, s, ok
}
func bytesAny(v any) ([]byte, bool) {
	switch b := v.(type) {
	case []byte:
		return b, true
	default:
		return nil, false
	}
}
func stringAny(v any) string { s, _ := v.(string); return s }
func buildCPD(i Identity) (map[string]any, error) {
	for _, k := range []string{"X-Apple-I-MD", "X-Apple-I-MD-M", "X-Apple-I-MD-LU", "X-Mme-Device-Id", "X-Mme-Client-Info"} {
		if i[k] == "" || strings.ContainsAny(i[k], "\r\n") {
			return nil, fmt.Errorf("missing %s", k)
		}
	}
	rinfo := i["X-Apple-I-MD-RINFO"]
	if _, e := strconv.ParseUint(rinfo, 10, 64); e != nil {
		return nil, e
	}
	locale := i["X-Apple-Locale"]
	if locale == "" {
		locale = "en_US"
	}
	cpd := map[string]any{"X-Apple-I-MD": i["X-Apple-I-MD"], "X-Apple-I-MD-M": i["X-Apple-I-MD-M"], "X-Apple-I-MD-RINFO": rinfo, "X-Apple-I-MD-LU": i["X-Apple-I-MD-LU"], "X-Mme-Device-Id": i["X-Mme-Device-Id"], "bootstrap": true, "loc": locale}
	parts := strings.FieldsFunc(locale, func(r rune) bool { return r == '_' || r == '-' })
	if len(parts) > 1 && len(parts[len(parts)-1]) == 2 {
		cpd["cou"] = strings.ToUpper(parts[len(parts)-1])
	}
	return cpd, nil
}
func classifyApple(ec int, message string) (string, string) {
	m := strings.ToLower(strings.Join(strings.Fields(message), " "))
	switch {
	case ec == 0:
		return "valid", ""
	case strings.Contains(m, "the account does not exist"):
		return "not_found", safeAppleMessage(message)
	case strings.Contains(m, "password was entered incorrectly") || strings.Contains(m, "enter the correct password for this apple account") || strings.Contains(m, "incorrect username or password") || strings.Contains(m, "username or password is incorrect"):
		return "wrong_password", safeAppleMessage(message)
	case strings.Contains(m, "not active") || strings.Contains(m, "request access") || strings.Contains(m, "locked for security reasons"):
		return "security_lock", safeAppleMessage(message)
	case strings.Contains(m, "account is disabled") || strings.Contains(m, "account is locked") || strings.Contains(m, "has been locked") || strings.Contains(m, "has been disabled") || strings.Contains(m, "accountdisabled"):
		return "locked", safeAppleMessage(message)
	default:
		return "error", fmt.Sprintf("Apple 返回 ec=%d", ec)
	}
}
func safeAppleMessage(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 240 {
		s = s[:240]
	}
	return s
}
func kindFor(status string) string {
	if status == "error" {
		return "protocol"
	}
	return ""
}
func mockCheck(email, password string, started time.Time) Result {
	r := Result{Status: "valid", Stage: "complete", HTTP: 200, PasswordVerified: true, Latency: time.Since(started)}
	low := strings.ToLower(email)
	switch {
	case strings.Contains(low, "wrong"):
		r.Status = "wrong_password"
		r.PasswordVerified = false
	case strings.Contains(low, "2fa"):
		r.Status = "need_2fa"
	case strings.Contains(low, "locked"):
		r.Status = "locked"
		r.PasswordVerified = false
	case strings.Contains(low, "missing"):
		r.Status = "not_found"
		r.PasswordVerified = false
	}
	return r
}
