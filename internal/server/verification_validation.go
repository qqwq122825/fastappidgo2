package server

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

func validateAccounts(values []string) ([]string, []string, error) {
	if len(values) < 1 {
		return nil, nil, fmt.Errorf("账号至少需要 1 条")
	}
	accounts := make([]string, 0, len(values))
	labels := make([]string, 0, len(values))
	for index, raw := range values {
		value := strings.TrimSpace(raw)
		if !utf8.ValidString(value) || len(value) > 4096 || strings.ContainsAny(value, "\r\n\x00") {
			return nil, nil, fmt.Errorf("第 %d 条账号格式无效", index+1)
		}
		email, password, ok := strings.Cut(value, "----")
		email, password = strings.TrimSpace(email), strings.TrimSpace(password)
		if !ok || email == "" || password == "" {
			return nil, nil, fmt.Errorf("第 %d 条账号必须使用 账号----密码 格式", index+1)
		}
		accounts = append(accounts, email+"----"+password)
		labels = append(labels, email)
	}
	return accounts, labels, nil
}

func accountKey(value string) string {
	email, _, _ := strings.Cut(strings.TrimSpace(value), "----")
	return strings.TrimSpace(email)
}
