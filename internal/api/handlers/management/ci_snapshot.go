package management

import (
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"
	"unicode/utf8"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	log "github.com/sirupsen/logrus"
)

func (h *Handler) GetCISnapshot(c *gin.Context) {
	host, _, err := net.SplitHostPort(c.Request.RemoteAddr)
	if err != nil || !net.ParseIP(host).IsLoopback() {
		c.JSON(http.StatusForbidden, gin.H{"error": "CI status is available only on localhost"})
		return
	}
	data := readCISnapshot()
	if data == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "CI snapshot unavailable"})
		return
	}
	c.Data(http.StatusOK, "application/json", data)
}

func readCISnapshot() []byte {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	const maxBytes = 8 << 20
	if !filepath.IsAbs(home) {
		return nil
	}
	root, err := os.OpenRoot(home)
	if err != nil {
		return nil
	}
	defer closeCISnapshot(root)
	dir := ""
	for _, part := range []string{"60x", "gt", ".ciwatch", "board"} {
		dir = filepath.Join(dir, part)
		info, err := root.Lstat(dir)
		if err != nil || !info.IsDir() {
			return nil
		}
	}
	path := filepath.Join(dir, "data.json")
	info, err := root.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxBytes {
		return nil
	}
	f, err := root.Open(path)
	if err != nil {
		return nil
	}
	defer closeCISnapshot(f)
	opened, err := f.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil || len(data) > maxBytes || !utf8.Valid(data) || !ojson.ValidBytes(data) {
		return nil
	}
	return projectCISnapshot(ojson.ParseBytes(data))
}

func projectCISnapshot(src ojson.Result) []byte {
	if !src.IsObject() {
		return nil
	}
	keys := []string{"generated_at", "errors", "windows", "runs", "local", "notes"}
	if src.Get("locations").Exists() {
		keys = append(keys, "locations")
	}
	if review := src.Get("review"); review.Type != ojson.Null {
		if !review.IsObject() {
			return nil
		}
		keys = append(keys, "review.generated_at", "review.summary", "review.findings")
	}
	doc := ojson.NewDocString("{}")
	for _, key := range keys {
		value := src.Get(key)
		if !validCIField(key, value) || doc.SetRaw(key, value.Raw) != nil {
			return nil
		}
	}
	return doc.Bytes()
}

func validCIField(key string, value ojson.Result) bool {
	switch key {
	case "generated_at", "review.generated_at":
		_, err := time.Parse(time.RFC3339, value.String())
		return value.Type == ojson.String && err == nil
	case "review.summary":
		return value.Type == ojson.String
	}
	if !value.IsArray() {
		return false
	}
	valid := true
	value.ForEach(func(_, item ojson.Result) bool {
		switch key {
		case "errors", "notes", "review.findings":
			valid = item.Type == ojson.String
		case "locations":
			valid = item.IsObject() && item.Get("name").Type == ojson.String &&
				item.Get("where").Type == ojson.String && item.Get("when").Type == ojson.String
		default:
			valid = item.IsObject()
		}
		return valid
	})
	return valid
}

func closeCISnapshot(c io.Closer) {
	if err := c.Close(); err != nil {
		log.Warn("Failed to close CI snapshot resource")
	}
}
