package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

const settingsFixtureSource = "https://proxy.example.test/api?token=FIXTURE-PROXY-SOURCE-SECRET"
const settingsFixtureFallback = "https://environment.example.test/api?token=FIXTURE-ENV-SOURCE-SECRET"

func settingsTempDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func settingsRequest(h http.Handler, method, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "http://127.0.0.1/api/settings/proxy", strings.NewReader(body))
	r.RemoteAddr = "127.0.0.1:12345"
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func settingsBody(source string) string {
	body, _ := json.Marshal(proxySettingsFile{ProxyAPIURL: source})
	return string(body)
}

func assertSettingsReply(t *testing.T, w *httptest.ResponseRecorder, configured, saved bool) {
	t.Helper()
	var value map[string]any
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &value) != nil || len(value) != 2 || value["proxy_configured"] != configured || value["proxy_saved"] != saved {
		t.Fatalf("unexpected settings response: status=%d body=%s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "SECRET") || strings.Contains(w.Body.String(), "example.test") {
		t.Fatal("saved source exposed in settings response")
	}
}

func TestProxySettingsSaveRestartDelete(t *testing.T) {
	path := filepath.Join(settingsTempDir(t), "private", "proxy-source.json")
	cfg := Config{ProxySettingsPath: path, ProxyAPIURL: settingsFixtureFallback}
	s := New(cfg)
	assertSettingsReply(t, settingsRequest(s.Handler(), "PUT", settingsBody(settingsFixtureSource)), true, true)
	if s.proxySource() != settingsFixtureSource {
		t.Fatal("saved source did not override environment fallback")
	}
	for _, check := range []struct {
		path string
		mode os.FileMode
	}{{path, 0600}, {filepath.Dir(path), 0700}} {
		info, err := os.Stat(check.path)
		if err != nil || info.Mode().Perm() != check.mode {
			t.Fatalf("incorrect private file/directory permissions: %v", err)
		}
	}
	restarted := New(cfg)
	if restarted.proxySource() != settingsFixtureSource {
		t.Fatal("saved source did not survive a new server instance")
	}
	config := request(t, restarted.Handler(), "GET", "/api/config", "")
	if strings.Contains(config.Body.String(), "SECRET") || strings.Contains(config.Body.String(), "proxy.example.test") {
		t.Fatal("saved source leaked through config")
	}
	var fields map[string]any
	if err := json.Unmarshal(config.Body.Bytes(), &fields); err != nil || fields["proxy_saved"] != true {
		t.Fatal("config did not report the saved flag")
	}
	assertSettingsReply(t, settingsRequest(restarted.Handler(), "DELETE", ""), true, false)
	if restarted.proxySource() != settingsFixtureFallback {
		t.Fatal("deleting saved source did not restore immutable environment fallback")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("settings file still present after deletion")
	}
	assertSettingsReply(t, settingsRequest(restarted.Handler(), "DELETE", ""), true, false)
	if configured, saved, _ := New(Config{ProxySettingsPath: path}).proxySettingsStatus(); configured || saved {
		t.Fatal("deleted preference survived restart")
	}
}

func TestProxySettingsValidation(t *testing.T) {
	s := New(Config{ProxySettingsPath: filepath.Join(settingsTempDir(t), "proxy-source.json")})
	for _, body := range []string{
		`{`, `{}`, `null`, `{"proxy_api_url":null}`, `{"proxy_api_url":""}`,
		`{"proxy_api_url":"ftp://proxy.example.test"}`, `{"proxy_api_url":"https://proxy.example.test/#fragment"}`,
		`{"proxy_api_url":"https://proxy.example.test/path with spaces"}`, `{"proxy_api_url":"https:///no-host"}`,
		`{"proxy_api_url":"https://proxy.example.test","unknown":true}`,
		settingsBody(settingsFixtureSource) + ` {}`, settingsBody("https://proxy.example.test/" + strings.Repeat("x", 4096)),
		strings.Repeat("x", 9000),
	} {
		w := settingsRequest(s.Handler(), "PUT", body)
		if w.Code != http.StatusBadRequest || strings.Contains(w.Body.String(), "SECRET") {
			t.Fatalf("invalid input accepted or echoed: status=%d", w.Code)
		}
	}
	for _, source := range []string{settingsFixtureSource, "http://proxy.example.test/api?num=1", "socks5://user:fixture-password@127.0.0.1:1080", "socks5h://127.0.0.1:1080"} {
		assertSettingsReply(t, settingsRequest(s.Handler(), "PUT", settingsBody(source)), true, true)
	}
	r := httptest.NewRequest("PUT", "http://localhost/api/settings/proxy", strings.NewReader(settingsBody(settingsFixtureSource)))
	r.RemoteAddr = "127.0.0.1:12345"
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	if w.Code != http.StatusUnsupportedMediaType {
		t.Fatal("missing JSON content type accepted")
	}
}

func TestProxySettingsRemoteSameOriginAllowed(t *testing.T) {
	s := New(Config{ProxySettingsPath: filepath.Join(settingsTempDir(t), "proxy-source.json")})
	for _, test := range []struct {
		host, peer, origin string
		status             int
	}{
		{"127.0.0.1:8080", "127.0.0.1:12345", "http://127.0.0.1:8080", 200},
		{"localhost:8080", "127.0.0.1:12345", "", 200},
		{"[::1]:8080", "[::1]:12345", "http://[::1]:8080", 200},
		{"69.30.245.10:50149", "198.51.100.20:23456", "http://69.30.245.10:50149", 200},
		{"console.example.test:8080", "192.0.2.1:12345", "", 200},
		{"69.30.245.10:50149", "198.51.100.20:23456", "http://evil.example.test", 403},
		{"69.30.245.10:50149", "198.51.100.20:23456", "https://69.30.245.10:50149", 403},
		{"69.30.245.10:50149", "198.51.100.20:23456", "http://69.30.245.10:50149/path", 403},
	} {
		for _, method := range []string{"PUT", "DELETE"} {
			r := httptest.NewRequest(method, "http://"+test.host+"/api/settings/proxy", strings.NewReader(settingsBody(settingsFixtureSource)))
			r.RemoteAddr = test.peer
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("Origin", test.origin)
			w := httptest.NewRecorder()
			s.Handler().ServeHTTP(w, r)
			if w.Code != test.status {
				t.Fatalf("%s host=%s origin=%s returned %d, want %d", method, test.host, test.origin, w.Code, test.status)
			}
		}
	}
}

func TestProxySettingsInvalidFilesAndFailureVisibility(t *testing.T) {
	for _, kind := range []string{"invalid_json", "unknown_field", "insecure_file", "symlink", "directory", "oversized_file", "insecure_directory"} {
		t.Run(kind, func(t *testing.T) {
			root := settingsTempDir(t)
			path := filepath.Join(root, "proxy-source.json")
			body := settingsBody(settingsFixtureSource)
			switch kind {
			case "invalid_json":
				body = "FIXTURE-INVALID-FILE-SECRET"
			case "unknown_field":
				body = `{"proxy_api_url":"https://proxy.example.test","unknown":true}`
			case "oversized_file":
				body += strings.Repeat(" ", 9000)
			}
			if kind == "symlink" {
				target := filepath.Join(root, "unrelated-secret")
				if err := os.WriteFile(target, []byte(body), 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, path); err != nil {
					t.Fatal(err)
				}
			} else if kind == "directory" {
				if err := os.Mkdir(path, 0700); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := os.WriteFile(path, []byte(body), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if kind == "insecure_file" {
				if err := os.Chmod(path, 0644); err != nil {
					t.Fatal(err)
				}
			}
			if kind == "insecure_directory" {
				if err := os.Chmod(root, 0755); err != nil {
					t.Fatal(err)
				}
				defer os.Chmod(root, 0700)
			}
			s := New(Config{ProxySettingsPath: path, ProxyAPIURL: settingsFixtureFallback})
			configured, saved, message := s.proxySettingsStatus()
			if !configured || saved || message == "" || s.proxySource() != settingsFixtureFallback {
				t.Fatal("unsafe file was used, fallback lost, or load error hidden")
			}
			w := request(t, s.Handler(), "GET", "/api/config", "")
			if strings.Contains(w.Body.String(), "SECRET") || strings.Contains(w.Body.String(), root) || !strings.Contains(w.Body.String(), "proxy_settings_error") {
				t.Fatal("load failure leaked details or was hidden")
			}
			if kind == "symlink" || kind == "directory" || kind == "insecure_directory" {
				for _, method := range []string{"PUT", "DELETE"} {
					w := settingsRequest(s.Handler(), method, settingsBody(settingsFixtureSource))
					if w.Code != 500 || strings.Contains(w.Body.String(), "SECRET") || strings.Contains(w.Body.String(), root) {
						t.Fatalf("unsafe destination did not fail safely: %d", w.Code)
					}
				}
			} else {
				assertSettingsReply(t, settingsRequest(s.Handler(), "PUT", settingsBody(settingsFixtureSource)), true, true)
				if _, _, message := s.proxySettingsStatus(); message != "" {
					t.Fatal("successful repair retained load error")
				}
			}
		})
	}
	root := settingsTempDir(t)
	blocker := filepath.Join(root, "FIXTURE-PATH-SECRET")
	if err := os.WriteFile(blocker, []byte("not a directory"), 0600); err != nil {
		t.Fatal(err)
	}
	s := New(Config{ProxySettingsPath: filepath.Join(blocker, "proxy-source.json")})
	for _, method := range []string{"PUT", "DELETE"} {
		w := settingsRequest(s.Handler(), method, settingsBody(settingsFixtureSource))
		if w.Code != 500 || strings.Contains(w.Body.String(), "SECRET") {
			t.Fatalf("filesystem failure reported success or leaked: %d", w.Code)
		}
	}
	if configured, saved, _ := s.proxySettingsStatus(); configured || saved {
		t.Fatal("failed write mutated live source")
	}
}

func TestProxySettingsConcurrentReadsAndWrites(t *testing.T) {
	s := New(Config{ProxySettingsPath: filepath.Join(settingsTempDir(t), "private", "proxy-source.json"), ProxyAPIURL: settingsFixtureFallback})
	h := s.Handler()
	var workers sync.WaitGroup
	for i := 0; i < 12; i++ {
		workers.Add(1)
		go func(i int) {
			defer workers.Done()
			for n := 0; n < 4; n++ {
				method := "PUT"
				if i%2 == 0 {
					method = "DELETE"
				}
				if w := settingsRequest(h, method, settingsBody(settingsFixtureSource)); w.Code != 200 {
					t.Errorf("concurrent settings status=%d", w.Code)
				}
				s.proxySource()
				s.proxySettingsStatus()
				w := request(t, h, "GET", "/api/config", "")
				if w.Code != 200 || strings.Contains(w.Body.String(), "SECRET") {
					t.Error("unsafe concurrent config response")
				}
			}
		}(i)
	}
	workers.Wait()
}
