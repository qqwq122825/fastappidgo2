package server

import (
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

const maxProxySourceBytes = 4096
const proxySettingsLoadError = "无法读取本地代理配置；请重新保存、删除或检查配置文件权限"

// This file contains a local operator preference only. It never fetches a proxy,
// creates a run, changes concurrency, or returns a saved URL to the browser.
type proxySettingsFile struct {
	ProxyAPIURL string `json:"proxy_api_url"`
}

func validProxySource(raw string) bool {
	return len(raw) > 0 && len(raw) <= maxProxySourceBytes &&
		!strings.ContainsAny(raw, " \t\r\n") &&
		validURL(raw, "http", "https", "socks5", "socks5h")
}

func (s *Server) loadProxySettings() {
	path := s.cfg.ProxySettingsPath
	if path == "" {
		root, err := os.UserConfigDir()
		if err != nil {
			s.proxySettingsError = proxySettingsLoadError
			return
		}
		path = filepath.Join(root, "proxyflow", "proxy-source.json")
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		s.proxySettingsError = proxySettingsLoadError
		return
	}
	s.cfg.ProxySettingsPath = absolute
	info, err := os.Lstat(absolute)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || info.Size() > 8192 || privateSettingsDirectory(filepath.Dir(absolute)) != nil {
		s.proxySettingsError = proxySettingsLoadError
		return
	}
	file, err := os.Open(absolute)
	if err != nil {
		s.proxySettingsError = proxySettingsLoadError
		return
	}
	defer file.Close()
	var saved proxySettingsFile
	decoder := json.NewDecoder(io.LimitReader(file, 8193))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&saved); err != nil || !validProxySource(saved.ProxyAPIURL) {
		s.proxySettingsError = proxySettingsLoadError
		return
	}
	if decoder.Decode(new(any)) != io.EOF {
		s.proxySettingsError = proxySettingsLoadError
		return
	}
	s.savedProxyAPIURL = saved.ProxyAPIURL
}

func privateSettingsDirectory(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	// Never chmod an existing user-selected parent such as /tmp or $HOME.
	// A caller-provided directory must already be private; newly created ones
	// below are 0700. Refuse symlinks rather than following another location.
	if !info.IsDir() || info.Mode().Perm() != 0700 {
		return errors.New("settings directory is not private")
	}
	return nil
}

func (s *Server) proxySource() string {
	s.settingsMu.RLock()
	defer s.settingsMu.RUnlock()
	if s.savedProxyAPIURL != "" {
		return s.savedProxyAPIURL
	}
	return s.cfg.ProxyAPIURL
}

func (s *Server) proxySettingsStatus() (configured, saved bool, settingsError string) {
	s.settingsMu.RLock()
	defer s.settingsMu.RUnlock()
	return s.savedProxyAPIURL != "" || s.cfg.ProxyAPIURL != "", s.savedProxyAPIURL != "", s.proxySettingsError
}

func (s *Server) persistProxySource(source string) error {
	s.settingsMu.Lock()
	defer s.settingsMu.Unlock()
	path := s.cfg.ProxySettingsPath
	if path == "" {
		return errors.New("settings path unavailable")
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	if err := privateSettingsDirectory(dir); err != nil {
		return err
	}
	if info, err := os.Lstat(path); err == nil {
		if !info.Mode().IsRegular() {
			return errors.New("settings destination is not a regular file")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	file, err := os.CreateTemp(dir, ".proxy-source-")
	if err != nil {
		return err
	}
	name := file.Name()
	defer os.Remove(name)
	// CreateTemp is 0600; explicitly set it before writing secret bytes.
	if err := file.Chmod(0600); err != nil {
		file.Close()
		return err
	}
	if err := json.NewEncoder(file).Encode(proxySettingsFile{ProxyAPIURL: source}); err != nil {
		file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if err := os.Rename(name, path); err != nil {
		return err
	}
	s.savedProxyAPIURL = source
	s.proxySettingsError = ""
	return nil
}

func (s *Server) removeProxySource() error {
	s.settingsMu.Lock()
	defer s.settingsMu.Unlock()
	path := s.cfg.ProxySettingsPath
	if path == "" {
		return errors.New("settings path unavailable")
	}
	if info, err := os.Lstat(path); err == nil {
		if !info.Mode().IsRegular() {
			return errors.New("settings destination is not a regular file")
		}
		if err := privateSettingsDirectory(filepath.Dir(path)); err != nil {
			return err
		}
		if err := os.Remove(path); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	s.savedProxyAPIURL = ""
	s.proxySettingsError = ""
	return nil
}

func settingsLoopbackHost(hostport string) bool {
	host := hostport
	if value, _, err := net.SplitHostPort(hostport); err == nil {
		host = value
	}
	host = strings.Trim(host, "[]")
	return strings.EqualFold(host, "localhost") || net.ParseIP(host) != nil && net.ParseIP(host).IsLoopback()
}

func allowProxySettingsWrite(w http.ResponseWriter, r *http.Request) bool {
	// Combined with Handler's same-Origin check, this also rejects DNS rebinding
	// Host values. The endpoint deliberately does not support remote hostnames.
	peer, _, peerError := net.SplitHostPort(r.RemoteAddr)
	ip := net.ParseIP(peer)
	if !settingsLoopbackHost(r.Host) || peerError != nil || ip == nil || !ip.IsLoopback() {
		respond(w, http.StatusForbidden, map[string]string{"error": "代理配置仅允许通过本机地址修改"})
		return false
	}
	if origin := r.Header.Get("Origin"); origin != "" {
		u, err := url.Parse(origin)
		scheme := "http"
		if r.TLS != nil {
			scheme = "https"
		}
		if err != nil || u.Scheme != scheme || !strings.EqualFold(u.Host, r.Host) || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
			respond(w, http.StatusForbidden, map[string]string{"error": "拒绝跨站请求"})
			return false
		}
	}
	return true
}

func (s *Server) respondProxySettings(w http.ResponseWriter) {
	configured, saved, _ := s.proxySettingsStatus()
	respond(w, http.StatusOK, map[string]bool{"proxy_configured": configured, "proxy_saved": saved})
}

func (s *Server) putProxySettings(w http.ResponseWriter, r *http.Request) {
	if !allowProxySettingsWrite(w, r) {
		return
	}
	if !strings.HasPrefix(strings.ToLower(r.Header.Get("Content-Type")), "application/json") {
		respond(w, http.StatusUnsupportedMediaType, map[string]string{"error": "需要 application/json"})
		return
	}
	var value proxySettingsFile
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&value); err != nil || decoder.Decode(new(any)) != io.EOF || !validProxySource(value.ProxyAPIURL) {
		respond(w, http.StatusBadRequest, map[string]string{"error": "需要有效的 HTTP(S) 或 SOCKS5 代理地址，长度不得超过 4096 字节"})
		return
	}
	if err := s.persistProxySource(value.ProxyAPIURL); err != nil {
		respond(w, http.StatusInternalServerError, map[string]string{"error": "无法保存本地代理配置；请检查配置目录和文件权限"})
		return
	}
	s.respondProxySettings(w)
}

func (s *Server) deleteProxySettings(w http.ResponseWriter, r *http.Request) {
	if !allowProxySettingsWrite(w, r) {
		return
	}
	if err := s.removeProxySource(); err != nil {
		respond(w, http.StatusInternalServerError, map[string]string{"error": "无法删除本地代理配置；请检查配置目录和文件权限"})
		return
	}
	s.respondProxySettings(w)
}
