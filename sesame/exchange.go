package main

// Tauschordner auf der Client-Seite: Dateien kommen über denselben HTTP-Port
// wie Heartbeat und Aufträge. Große Dateien laufen stückweise mit Fortsetzen,
// damit eine abgerissene Verbindung nicht den ganzen Transfer kostet.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const pushChunk = 8 << 20 // 8 MiB pro Stück

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit && exp < 4; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTP"[exp])
}

type fileEntry struct {
	Name     string `json:"name"`
	Size     int64  `json:"size"`
	Modified string `json:"modified"`
	Expires  string `json:"expires"`
}

// transferClient has no short timeout: a 3 GB file over a slow uplink would
// otherwise be cancelled by the 20 s used for API calls.
func transferClient() *http.Client {
	return &http.Client{Transport: &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		ResponseHeaderTimeout: 60 * time.Second,
		IdleConnTimeout:       90 * time.Second,
	}}
}

type hubRef struct {
	cfgPath  *string
	hubFlag  *string
	pf       *string
	required string
}

func (h hubRef) resolve() (string, error) {
	hub := hubURL("", *h.hubFlag)
	if hub == "" && *h.cfgPath != "" {
		if cfg, err := loadSealed(*h.cfgPath, *h.pf); err == nil {
			hub = hubURL(cfg.Agent.Hub, "")
		}
	}
	if hub == "" {
		msg := h.required
		if msg == "" {
			msg = "Hub fehlt: --hub http://host:7331 oder --config <bundle>"
		}
		return "", errors.New(msg)
	}
	return hub, nil
}

func cmdFiles(args []string) int {
	fs := flag.NewFlagSet("files", flag.ExitOnError)
	hub := hubRef{cfgPath: fs.String("config", "", "sealed bundle (for the hub URL)"),
		hubFlag: fs.String("hub", "", "hub API base URL"),
		pf:      fs.String("passphrase-file", "", "file holding the passphrase")}
	asJSON := fs.Bool("json", false, "machine readable")
	_ = fs.Parse(args)

	base, err := hub.resolve()
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 2
	}
	var res struct {
		Files         []fileEntry `json:"files"`
		RetentionDays int         `json:"retention_days"`
		UsedBytes     int64       `json:"used_bytes"`
	}
	if _, err := hubRequest(base, http.MethodGet, "/files", nil, &res); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 6
	}
	if *asJSON {
		b, _ := json.MarshalIndent(res, "", "  ")
		fmt.Println(string(b))
		return 0
	}
	if len(res.Files) == 0 {
		fmt.Printf("Tauschordner ist leer (%d Tage Aufbewahrung)\n", res.RetentionDays)
		return 0
	}
	fmt.Printf("%-40s %12s  %s\n", "Name", "Größe", "läuft ab")
	for _, f := range res.Files {
		fmt.Printf("%-40s %12s  %s\n", f.Name, humanBytes(f.Size), f.Expires)
	}
	fmt.Printf("\nBelegt: %s · Dateien werden nach %d Tagen gelöscht\n", humanBytes(res.UsedBytes), res.RetentionDays)
	return 0
}

// pullFile downloads one file into dir and resumes a previous .part if there is
// one. Returns the local path.
func pullFile(hub, name, dir string, progress bool) (string, error) {
	if err := validFileName(name); err != nil {
		return "", err
	}
	dest := filepath.Join(dir, name)
	part := dest + ".part"
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	var offset int64
	if st, err := os.Stat(part); err == nil {
		offset = st.Size()
	}
	req, err := http.NewRequest(http.MethodGet, hub+"/files/"+name, nil)
	if err != nil {
		return "", err
	}
	if offset > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
	}
	resp, err := transferClient().Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return "", errors.New("keine Datei mit diesem Namen im Tauschordner")
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return "", fmt.Errorf("Hub antwortet %s", resp.Status)
	}
	flags := os.O_CREATE | os.O_WRONLY
	if offset > 0 && resp.StatusCode == http.StatusPartialContent {
		flags |= os.O_APPEND
	} else {
		offset = 0
		flags |= os.O_TRUNC
	}
	f, err := os.OpenFile(part, flags, 0o644)
	if err != nil {
		return "", err
	}
	start := time.Now()
	done := make(chan struct{})
	cr := &countingReader{r: resp.Body}
	if progress {
		total := resp.ContentLength
		if total > 0 {
			total += offset
		}
		go progressLoop(func() int64 { return offset + cr.n }, total, start, done)
	}
	n, err := io.Copy(f, cr)
	close(done)
	f.Close()
	if err != nil {
		return "", err
	}
	if err := os.Rename(part, dest); err != nil {
		return "", err
	}
	if progress {
		fmt.Fprintf(os.Stderr, "\r%s: %s in %s%s\n", name, humanBytes(offset+n),
			time.Since(start).Round(time.Second), strings.Repeat(" ", 12))
	}
	return dest, nil
}

func pushFile(hub, path, name string, progress bool) error {
	if name == "" {
		name = filepath.Base(path)
	}
	if err := validFileName(name); err != nil {
		return err
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	size := info.Size()

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return err
	}
	sum := hex.EncodeToString(h.Sum(nil))

	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	start := time.Now()
	done := make(chan struct{})
	sentPtr := new(int64)
	if progress {
		go progressLoop(func() int64 { return *sentPtr }, size, start, done)
	}
	defer close(done)

	var sent int64
	for sent < size {
		chunk := int64(pushChunk)
		if size-sent < chunk {
			chunk = size - sent
		}
		body := io.NewSectionReader(f, sent, chunk)
		err := pushChunkAt(hub, name, sent, body, chunk)
		if err != nil {
			// Der Hub sagt, wie viel er hat — von dort weiter, nicht von vorn.
			if oe, ok := err.(offsetError); ok {
				if _, seekErr := f.Seek(oe.offset, io.SeekStart); seekErr != nil {
					return seekErr
				}
				sent = oe.offset
				continue
			}
			return err
		}
		sent += chunk
		*sentPtr = sent
	}
	if progress {
		fmt.Fprintf(os.Stderr, "\r%s: %s in %s%s\n", name, humanBytes(size),
			time.Since(start).Round(time.Second), strings.Repeat(" ", 12))
	}
	var res struct {
		OK   bool      `json:"ok"`
		File fileEntry `json:"file"`
	}
	if _, err := hubRequest(hub, http.MethodPost,
		fmt.Sprintf("/files/%s?done=1&sha256=%s", name, sum), nil, &res); err != nil {
		return err
	}
	return nil
}

type offsetError struct {
	offset int64
	msg    string
}

// fatalError marks a failure that a retry cannot fix (file too large, wrong
// checksum) — the push loop stops instead of hammering the hub.
type fatalError struct{ msg string }

func (e fatalError) Error() string { return e.msg }

func (e offsetError) Error() string { return e.msg }

func pushChunkAt(hub, name string, offset int64, body io.Reader, size int64) error {
	url := fmt.Sprintf("%s/files/%s?offset=%d", hub, name, offset)
	req, err := http.NewRequest(http.MethodPost, url, body)
	if err != nil {
		return err
	}
	req.ContentLength = size
	resp, err := transferClient().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var out struct {
		OK     bool   `json:"ok"`
		Error  string `json:"error"`
		Offset int64  `json:"offset"`
	}
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	_ = json.Unmarshal(data, &out)
	if resp.StatusCode/100 == 2 && out.OK {
		return nil
	}
	if resp.StatusCode == http.StatusRequestEntityTooLarge {
		return fatalError{msg: out.Error}
	}
	if out.Offset > 0 && out.Offset != offset {
		return offsetError{offset: out.Offset, msg: out.Error}
	}
	if out.Error == "" {
		out.Error = strings.TrimSpace(string(data))
	}
	return errors.New("upload: " + out.Error)
}

// countingReader reports how much has been read so far, for the progress line.
type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

func progressLoop(current func() int64, total int64, start time.Time, stop <-chan struct{}) {
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			done := current()
			rate := ""
			if secs := time.Since(start).Seconds(); secs > 1 && done > 0 {
				rate = " · " + humanBytes(int64(float64(done)/secs)) + "/s"
			}
			of := ""
			if total > 0 {
				of = " / " + humanBytes(total)
			}
			fmt.Fprintf(os.Stderr, "\r  %s%s%s", humanBytes(done), of, rate)
		}
	}
}

// parseInterleaved erlaubt "push datei --hub URL" genauso wie "push --hub URL
// datei". Das flag-Paket hört beim ersten Nicht-Flag auf, sonst bliebe --hub
// hinter dem Dateinamen ungeparst und der Hub wäre plötzlich "nicht gesetzt".
func parseInterleaved(fs *flag.FlagSet, args []string) []string {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return pos
		}
		rest := fs.Args()
		if len(rest) == 0 {
			return pos
		}
		pos = append(pos, rest[0])
		args = rest[1:]
	}
}

func validFileName(name string) error {
	if name == "" || len(name) > 180 {
		return errors.New("ungültiger Dateiname")
	}
	if strings.ContainsAny(name, "/\\") || strings.Contains(name, "..") || strings.HasPrefix(name, ".") {
		return errors.New("nur ein Dateiname, kein Pfad")
	}
	return nil
}

func cmdPull(args []string) int {
	fs := flag.NewFlagSet("pull", flag.ExitOnError)
	hub := hubRef{cfgPath: fs.String("config", "", "sealed bundle (for the hub URL)"),
		hubFlag: fs.String("hub", "", "hub API base URL"),
		pf:      fs.String("passphrase-file", "", "file holding the passphrase")}
	dir := fs.String("dir", ".", "target directory (the work folder)")
	pos := parseInterleaved(fs, args)

	if len(pos) < 1 {
		fmt.Fprintln(os.Stderr, "usage: sesame pull <name> [--dir ORDNER] [--hub URL | --config bundle]")
		return 2
	}
	base, err := hub.resolve()
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 2
	}
	path, err := pullFile(base, pos[0], *dir, true)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 6
	}
	fmt.Println(path)
	return 0
}

func cmdPush(args []string) int {
	fs := flag.NewFlagSet("push", flag.ExitOnError)
	hub := hubRef{cfgPath: fs.String("config", "", "sealed bundle (for the hub URL)"),
		hubFlag: fs.String("hub", "", "hub API base URL"),
		pf:      fs.String("passphrase-file", "", "file holding the passphrase")}
	name := fs.String("name", "", "name in the exchange folder (default: file name)")
	retries := fs.Int("retries", 3, "how often a broken chunk is retried")
	pos := parseInterleaved(fs, args)

	if len(pos) < 1 {
		fmt.Fprintln(os.Stderr, "usage: sesame push <datei> [--name NAME] [--hub URL | --config bundle]")
		return 2
	}
	base, err := hub.resolve()
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 2
	}
	path := pos[0]
	var lastErr error
	for attempt := 1; attempt <= *retries; attempt++ {
		if err := pushFile(base, path, *name, true); err == nil {
			fmt.Printf("%s → %s/files/%s\n", filepath.Base(path), base, defaultName(*name, path))
			return 0
		} else {
			lastErr = err
			var fe fatalError
			if errors.As(err, &fe) {
				break
			}
			if attempt < *retries {
				fmt.Fprintf(os.Stderr, "  Versuch %d fehlgeschlagen (%v), neuer Versuch in %ds\n",
					attempt, err, attempt*2)
				time.Sleep(time.Duration(attempt*2) * time.Second)
			}
		}
	}
	fmt.Fprintln(os.Stderr, "error:", lastErr)
	return 6
}

func defaultName(name, path string) string {
	if name != "" {
		return name
	}
	return filepath.Base(path)
}
