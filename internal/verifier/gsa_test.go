package verifier

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"howett.net/plist"
)

func TestEC22421ExplicitPasswordMessageIsConclusive(t *testing.T) {
	body, err := plist.Marshal(map[string]any{
		"Response": map[string]any{
			"Status": map[string]any{"ec": -22421, "em": "The password was entered incorrectly."},
		},
	}, plist.XMLFormat)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/x-xml-plist")
		_, _ = w.Write(body)
	}))
	defer server.Close()

	identity := Identity{
		"X-Apple-I-MD": "md", "X-Apple-I-MD-M": "mdm", "X-Apple-I-MD-RINFO": "17106176",
		"X-Apple-I-MD-LU": "lu", "X-Mme-Device-Id": "device", "X-Mme-Client-Info": "client",
	}
	result := Check(context.Background(), "fixture@example.test", "password", nil, identity, Config{GSAURL: server.URL, Timeout: time.Second})
	if result.Status != "wrong_password" || result.Kind != "" || result.AppleEC == nil || *result.AppleEC != -22421 {
		t.Fatalf("result=%+v", result)
	}
}
