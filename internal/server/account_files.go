package server

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

const savedAccountFilesDirectory = "account-files"

type savedAccountFile struct {
	ID         string    `json:"id"`
	Name       string    `json:"name"`
	Size       int64     `json:"size"`
	Accounts   int       `json:"accounts"`
	UploadedAt time.Time `json:"uploaded_at"`
}

type pendingSavedAccountFile struct {
	file *os.File
	temp string
	id   string
	name string
}

func (s *Server) savedAccountFilesDir() string {
	return filepath.Join(s.cfg.DeviceRoot, savedAccountFilesDirectory)
}

func cleanUploadedAccountFilename(value string) string {
	value = strings.TrimSpace(filepath.Base(value))
	if !utf8.ValidString(value) || value == "." || value == "" {
		return "accounts.txt"
	}
	value = strings.Map(func(r rune) rune {
		if r < 32 || r == 127 || r == '/' || r == '\\' {
			return -1
		}
		return r
	}, value)
	if len(value) > 160 {
		value = value[:160]
		for !utf8.ValidString(value) {
			value = value[:len(value)-1]
		}
	}
	if strings.TrimSpace(value) == "" {
		return "accounts.txt"
	}
	return value
}

func validSavedAccountFileID(id string) bool {
	if len(id) != 24 {
		return false
	}
	_, err := hex.DecodeString(id)
	return err == nil
}

func (s *Server) beginSavedAccountFile(name string) (*pendingSavedAccountFile, error) {
	dir := s.savedAccountFilesDir()
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	_ = os.Chmod(dir, 0700)
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		return nil, err
	}
	id := hex.EncodeToString(b)
	f, err := os.OpenFile(filepath.Join(dir, "."+id+".upload"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return nil, err
	}
	return &pendingSavedAccountFile{file: f, temp: f.Name(), id: id, name: cleanUploadedAccountFilename(name)}, nil
}

func (p *pendingSavedAccountFile) abort() {
	if p == nil {
		return
	}
	if p.file != nil {
		_ = p.file.Close()
	}
	_ = os.Remove(p.temp)
}

func (s *Server) finishSavedAccountFile(p *pendingSavedAccountFile, accounts int) (savedAccountFile, error) {
	if p == nil || p.file == nil || accounts < 1 {
		return savedAccountFile{}, errors.New("invalid saved account upload")
	}
	if err := p.file.Sync(); err != nil {
		p.abort()
		return savedAccountFile{}, err
	}
	info, err := p.file.Stat()
	if closeErr := p.file.Close(); err == nil {
		err = closeErr
	}
	p.file = nil
	if err != nil {
		p.abort()
		return savedAccountFile{}, err
	}
	dir := s.savedAccountFilesDir()
	dataPath := filepath.Join(dir, p.id+".txt")
	if err := os.Rename(p.temp, dataPath); err != nil {
		p.abort()
		return savedAccountFile{}, err
	}
	entry := savedAccountFile{ID: p.id, Name: p.name, Size: info.Size(), Accounts: accounts, UploadedAt: time.Now().UTC()}
	metadata, err := json.Marshal(entry)
	if err != nil {
		_ = os.Remove(dataPath)
		return savedAccountFile{}, err
	}
	metaTemp := filepath.Join(dir, "."+p.id+".json.tmp")
	if err := os.WriteFile(metaTemp, append(metadata, '\n'), 0600); err != nil {
		_ = os.Remove(dataPath)
		return savedAccountFile{}, err
	}
	metaPath := filepath.Join(dir, p.id+".json")
	if err := os.Rename(metaTemp, metaPath); err != nil {
		_ = os.Remove(metaTemp)
		_ = os.Remove(dataPath)
		return savedAccountFile{}, err
	}
	return entry, nil
}

func (s *Server) readSavedAccountFile(id string) (*os.File, savedAccountFile, error) {
	if !validSavedAccountFileID(id) {
		return nil, savedAccountFile{}, fs.ErrNotExist
	}
	dir := s.savedAccountFilesDir()
	metaPath := filepath.Join(dir, id+".json")
	metaBytes, err := os.ReadFile(metaPath)
	if err != nil || len(metaBytes) > 4096 {
		return nil, savedAccountFile{}, fs.ErrNotExist
	}
	var entry savedAccountFile
	if json.Unmarshal(metaBytes, &entry) != nil || entry.ID != id || entry.Accounts < 1 {
		return nil, savedAccountFile{}, fs.ErrNotExist
	}
	path := filepath.Join(dir, id+".txt")
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || info.Size() != entry.Size {
		return nil, savedAccountFile{}, fs.ErrNotExist
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, savedAccountFile{}, err
	}
	return f, entry, nil
}

func (s *Server) listSavedAccountFiles() []savedAccountFile {
	dir := s.savedAccountFilesDir()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return []savedAccountFile{}
	}
	files := make([]savedAccountFile, 0, len(entries)/2)
	for _, item := range entries {
		name := item.Name()
		if item.IsDir() || !strings.HasSuffix(name, ".json") {
			continue
		}
		id := strings.TrimSuffix(name, ".json")
		f, entry, err := s.readSavedAccountFile(id)
		if err != nil {
			continue
		}
		_ = f.Close()
		files = append(files, entry)
	}
	sort.Slice(files, func(i, j int) bool { return files[i].UploadedAt.After(files[j].UploadedAt) })
	return files
}

func (s *Server) accountFiles(w http.ResponseWriter, _ *http.Request) {
	respond(w, http.StatusOK, map[string]any{"files": s.listSavedAccountFiles()})
}

func decodedUploadFilename(r *http.Request) string {
	value := r.Header.Get("X-Account-Filename")
	if value == "" {
		return "accounts.txt"
	}
	decoded, err := url.PathUnescape(value)
	if err != nil {
		return "accounts.txt"
	}
	return decoded
}

func copySavedAccountUpload(dst io.Writer, src io.Reader) io.Reader {
	return io.TeeReader(src, dst)
}

func savedAccountFileError(err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("保存的账号文件不存在或已损坏")
	}
	return err
}
