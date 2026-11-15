// Command history-worker logs torrent addition/finish/deletion events (ruTorrent history parity).
package main

import (
	"bufio"
	"bytes"
	"crypto/sha1"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

type request struct {
	JSONRPC string          `json:"jsonrpc"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
	ID      any             `json:"id"`
}

type settings struct {
	Enabled     bool `json:"enabled"`
	LogAddition bool `json:"logAddition"`
	LogFinish   bool `json:"logFinish"`
	LogDeletion bool `json:"logDeletion"`
	Limit       int  `json:"limit"`
	IntervalSec int  `json:"intervalSec"`
}

type event struct {
	ID         string  `json:"id"`
	Action     string  `json:"action"` // addition|finish|deletion
	ActionTime int64   `json:"actionTime"`
	Hash       string  `json:"hash"`
	Name       string  `json:"name"`
	Size       int64   `json:"size"`
	Downloaded int64   `json:"downloaded"`
	Uploaded   int64   `json:"uploaded"`
	Ratio      float64 `json:"ratio"`
	Finished   int64   `json:"finished,omitempty"`
	Label      string  `json:"label,omitempty"`
}

type snapRow struct {
	Hash       string  `json:"hash"`
	Name       string  `json:"name"`
	SizeBytes  int64   `json:"sizeBytes"`
	DownTotal  int64   `json:"downTotal"`
	UpTotal    int64   `json:"upTotal"`
	Ratio      float64 `json:"ratio"`
	Complete   bool    `json:"complete"`
	FinishedAt int64   `json:"finishedAt,omitempty"`
	Label      string  `json:"label,omitempty"`
}

type torrentRow struct {
	Hash       string  `json:"hash"`
	Name       string  `json:"name"`
	SizeBytes  int64   `json:"sizeBytes"`
	DownTotal  int64   `json:"downTotal"`
	UpTotal    int64   `json:"upTotal"`
	Ratio      float64 `json:"ratio"`
	Complete   bool    `json:"complete"`
	FinishedAt int64   `json:"finishedAt"`
	Label      string  `json:"label"`
}

var (
	mu       sync.Mutex
	nextHost = int64(1)
	pending  = map[int64]chan hostReply{}
	outMu    sync.Mutex

	magnetPlaceholder = regexp.MustCompile(`(?i)^[0-9a-f]{40}\.meta$`)
)

type hostReply struct {
	result json.RawMessage
	err    string
}

func main() {
	go loopScan()

	in := bufio.NewScanner(os.Stdin)
	in.Buffer(make([]byte, 0, 64*1024), 8<<20)
	for in.Scan() {
		// Copy scanner bytes: host replies use json.RawMessage that must outlive the next Scan.
		line := append([]byte(nil), in.Bytes()...)
		if len(line) == 0 {
			continue
		}
		var probe map[string]json.RawMessage
		if err := json.Unmarshal(line, &probe); err != nil {
			continue
		}
		if _, hasMethod := probe["method"]; !hasMethod {
			var resp struct {
				ID     any             `json:"id"`
				Result json.RawMessage `json:"result"`
				Error  *struct {
					Message string `json:"message"`
				} `json:"error"`
			}
			if err := json.Unmarshal(line, &resp); err != nil {
				continue
			}
			idNum, ok := asInt64(resp.ID)
			if !ok {
				continue
			}
			mu.Lock()
			ch := pending[idNum]
			delete(pending, idNum)
			mu.Unlock()
			if ch == nil {
				continue
			}
			msg := ""
			if resp.Error != nil {
				msg = resp.Error.Message
			}
			ch <- hostReply{result: resp.Result, err: msg}
			continue
		}

		var req request
		if err := json.Unmarshal(line, &req); err != nil {
			continue
		}
		// Handle off the read loop so hostCall replies can be scanned.
		go handleRequest(req)
	}
}

func handleRequest(req request) {
	switch req.Method {
	case "fleet.handshake", "fleet.ping", "ext.activate", "ext.deactivate", "ext.health", "ext.upgrade":
		reply(req.ID, map[string]any{"ok": true})
	case "fleet.shutdown":
		reply(req.ID, map[string]any{"ok": true})
		os.Exit(0)
	case "ext.history.getSettings":
		st, err := loadSettings()
		if err != nil {
			replyErr(req.ID, err.Error())
			return
		}
		reply(req.ID, st)
	case "ext.history.saveSettings":
		var st settings
		if err := json.Unmarshal(req.Params, &st); err != nil {
			replyErr(req.ID, "invalid settings")
			return
		}
		if err := validateSettings(st); err != nil {
			replyErr(req.ID, err.Error())
			return
		}
		if err := saveSettings(&st); err != nil {
			replyErr(req.ID, err.Error())
			return
		}
		reply(req.ID, st)
	case "ext.history.list":
		var p struct {
			Since  int64  `json:"since"`
			Action string `json:"action"`
		}
		_ = json.Unmarshal(req.Params, &p)
		items, err := listEvents(p.Since, p.Action)
		if err != nil {
			replyErr(req.ID, err.Error())
			return
		}
		reply(req.ID, map[string]any{"items": items, "mode": p.Since == 0, "action": normalizeAction(p.Action)})
	case "ext.history.export":
		var p struct {
			Format string `json:"format"` // csv
			Action string `json:"action"`
			Since  int64  `json:"since"`
		}
		_ = json.Unmarshal(req.Params, &p)
		res, err := exportEvents(p.Format, p.Since, p.Action)
		if err != nil {
			replyErr(req.ID, err.Error())
			return
		}
		reply(req.ID, res)
	case "ext.history.scan":
		res, err := scanOnce()
		if err != nil {
			replyErr(req.ID, err.Error())
			return
		}
		reply(req.ID, res)
	case "ext.history.clear":
		if err := saveEvents(nil); err != nil {
			replyErr(req.ID, err.Error())
			return
		}
		reply(req.ID, map[string]any{"ok": true})
	case "ext.history.delete":
		var p struct {
			IDs []string `json:"ids"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			replyErr(req.ID, "invalid params")
			return
		}
		n, err := deleteEvents(p.IDs)
		if err != nil {
			replyErr(req.ID, err.Error())
			return
		}
		reply(req.ID, map[string]any{"ok": true, "deleted": n})
	default:
		replyErr(req.ID, fmt.Sprintf("method not found: %s", req.Method))
	}
}

func loopScan() {
	// Wait for handshake/storage to be ready.
	time.Sleep(3 * time.Second)
	for {
		st, err := loadSettings()
		interval := 15
		if err == nil && st.IntervalSec > 0 {
			interval = st.IntervalSec
		}
		if err == nil && st.Enabled {
			_, _ = scanOnce()
		}
		time.Sleep(time.Duration(interval) * time.Second)
	}
}

func validateSettings(st settings) error {
	if st.Limit < 3 {
		return fmt.Errorf("limit must be >= 3")
	}
	if st.Limit > 5000 {
		return fmt.Errorf("limit must be <= 5000")
	}
	if st.IntervalSec < 5 || st.IntervalSec > 3600 {
		return fmt.Errorf("intervalSec must be between 5 and 3600")
	}
	return nil
}

func defaultSettings() settings {
	return settings{
		Enabled:     true,
		LogAddition: true,
		LogFinish:   true,
		LogDeletion: true,
		Limit:       300,
		IntervalSec: 15,
	}
}

func scanOnce() (map[string]any, error) {
	st, err := loadSettings()
	if err != nil {
		return nil, err
	}
	raw, err := hostCall("fleet.torrents.list", map[string]any{})
	if err != nil {
		return nil, err
	}
	var wrap struct {
		Torrents []torrentRow `json:"torrents"`
	}
	if err := json.Unmarshal(raw, &wrap); err != nil {
		return nil, err
	}

	prev, err := loadSnapshot()
	if err != nil {
		return nil, err
	}
	first := len(prev) == 0

	cur := map[string]snapRow{}
	added, finished, deleted := 0, 0, 0
	newEvents := []event{}

	for _, t := range wrap.Torrents {
		hash := strings.ToUpper(strings.TrimSpace(t.Hash))
		if hash == "" {
			continue
		}
		row := snapRow{
			Hash:       hash,
			Name:       t.Name,
			SizeBytes:  t.SizeBytes,
			DownTotal:  t.DownTotal,
			UpTotal:    t.UpTotal,
			Ratio:      t.Ratio,
			Complete:   t.Complete,
			FinishedAt: t.FinishedAt,
			Label:      t.Label,
		}
		cur[hash] = row
		if first || isMagnetPlaceholder(t.Name) {
			continue
		}
		old, ok := prev[hash]
		if !ok {
			if st.LogAddition {
				newEvents = append(newEvents, makeEvent("addition", row))
				added++
			}
			continue
		}
		if st.LogFinish && !old.Complete && row.Complete {
			newEvents = append(newEvents, makeEvent("finish", row))
			finished++
		}
	}

	if !first && st.LogDeletion {
		for hash, old := range prev {
			if _, ok := cur[hash]; ok {
				continue
			}
			if isMagnetPlaceholder(old.Name) {
				continue
			}
			newEvents = append(newEvents, makeEvent("deletion", old))
			deleted++
		}
	}

	if err := saveSnapshot(cur); err != nil {
		return nil, err
	}
	if len(newEvents) > 0 {
		if err := appendEvents(newEvents, st.Limit); err != nil {
			return nil, err
		}
	}
	return map[string]any{
		"ok":       true,
		"added":    added,
		"finished": finished,
		"deleted":  deleted,
		"first":    first,
		"tracked":  len(cur),
	}, nil
}

func makeEvent(action string, row snapRow) event {
	now := time.Now().Unix()
	e := event{
		Action:     action,
		ActionTime: now,
		Hash:       row.Hash,
		Name:       row.Name,
		Size:       row.SizeBytes,
		Downloaded: row.DownTotal,
		Uploaded:   row.UpTotal,
		Ratio:      row.Ratio,
		Finished:   row.FinishedAt,
		Label:      row.Label,
	}
	sum := sha1.Sum([]byte(fmt.Sprintf("%s|%s|%d|%s|%d|%d", action, row.Hash, now, row.Name, row.UpTotal, row.DownTotal)))
	e.ID = hex.EncodeToString(sum[:])
	return e
}

func isMagnetPlaceholder(name string) bool {
	return magnetPlaceholder.MatchString(strings.TrimSpace(name))
}

func normalizeAction(action string) string {
	switch strings.ToLower(strings.TrimSpace(action)) {
	case "addition", "finish", "deletion":
		return strings.ToLower(strings.TrimSpace(action))
	default:
		return ""
	}
}

func listEvents(since int64, action string) ([]event, error) {
	items, err := loadEvents()
	if err != nil {
		return nil, err
	}
	want := normalizeAction(action)
	out := make([]event, 0, len(items))
	for _, e := range items {
		if since > 0 && e.ActionTime <= since {
			break
		}
		if want != "" && e.Action != want {
			continue
		}
		out = append(out, e)
	}
	return out, nil
}

func exportEvents(format string, since int64, action string) (map[string]any, error) {
	format = strings.ToLower(strings.TrimSpace(format))
	if format == "" {
		format = "csv"
	}
	if format != "csv" {
		return nil, fmt.Errorf("format must be csv")
	}
	items, err := listEvents(since, action)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	w := csv.NewWriter(&buf)
	_ = w.Write([]string{"id", "action", "actionTime", "hash", "name", "size", "downloaded", "uploaded", "ratio", "finished", "label"})
	for _, e := range items {
		_ = w.Write([]string{
			e.ID,
			e.Action,
			fmt.Sprintf("%d", e.ActionTime),
			e.Hash,
			e.Name,
			fmt.Sprintf("%d", e.Size),
			fmt.Sprintf("%d", e.Downloaded),
			fmt.Sprintf("%d", e.Uploaded),
			fmt.Sprintf("%.4f", e.Ratio),
			fmt.Sprintf("%d", e.Finished),
			e.Label,
		})
	}
	w.Flush()
	if err := w.Error(); err != nil {
		return nil, err
	}
	filename := "fleet-history.csv"
	if a := normalizeAction(action); a != "" {
		filename = fmt.Sprintf("fleet-history-%s.csv", a)
	}
	return map[string]any{
		"ok":         true,
		"format":     "csv",
		"count":      len(items),
		"action":     normalizeAction(action),
		"filename":   filename,
		"content":    buf.String(),
		"exportedAt": time.Now().UTC().Format(time.RFC3339),
	}, nil
}

func deleteEvents(ids []string) (int, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	want := map[string]struct{}{}
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id != "" {
			want[id] = struct{}{}
		}
	}
	items, err := loadEvents()
	if err != nil {
		return 0, err
	}
	kept := items[:0]
	deleted := 0
	for _, e := range items {
		if _, ok := want[e.ID]; ok {
			deleted++
			continue
		}
		kept = append(kept, e)
	}
	if err := saveEvents(kept); err != nil {
		return 0, err
	}
	return deleted, nil
}

func appendEvents(extra []event, limit int) error {
	items, err := loadEvents()
	if err != nil {
		return err
	}
	items = append(extra, items...)
	sort.SliceStable(items, func(i, j int) bool {
		return items[i].ActionTime > items[j].ActionTime
	})
	if limit < 3 {
		limit = 300
	}
	if len(items) > limit {
		items = items[:limit]
	}
	return saveEvents(items)
}

func loadSettings() (settings, error) {
	raw, err := hostCall("fleet.storage.get", map[string]any{"key": "settings"})
	if err != nil {
		return settings{}, err
	}
	if string(raw) == "null" || len(raw) == 0 {
		return defaultSettings(), nil
	}
	var st settings
	if err := json.Unmarshal(raw, &st); err != nil {
		return defaultSettings(), nil
	}
	def := defaultSettings()
	if st.Limit == 0 {
		st.Limit = def.Limit
	}
	if st.IntervalSec == 0 {
		st.IntervalSec = def.IntervalSec
	}
	return st, nil
}

func saveSettings(st *settings) error {
	_, err := hostCall("fleet.storage.put", map[string]any{"key": "settings", "value": st})
	return err
}

func loadEvents() ([]event, error) {
	raw, err := hostCall("fleet.storage.get", map[string]any{"key": "events"})
	if err != nil {
		return nil, err
	}
	if string(raw) == "null" || len(raw) == 0 {
		return []event{}, nil
	}
	var items []event
	if err := json.Unmarshal(raw, &items); err != nil {
		return []event{}, nil
	}
	sort.SliceStable(items, func(i, j int) bool {
		return items[i].ActionTime > items[j].ActionTime
	})
	return items, nil
}

func saveEvents(items []event) error {
	if items == nil {
		items = []event{}
	}
	_, err := hostCall("fleet.storage.put", map[string]any{"key": "events", "value": items})
	return err
}

func loadSnapshot() (map[string]snapRow, error) {
	raw, err := hostCall("fleet.storage.get", map[string]any{"key": "snapshot"})
	if err != nil {
		return nil, err
	}
	if string(raw) == "null" || len(raw) == 0 {
		return map[string]snapRow{}, nil
	}
	var m map[string]snapRow
	if err := json.Unmarshal(raw, &m); err != nil {
		return map[string]snapRow{}, nil
	}
	if m == nil {
		m = map[string]snapRow{}
	}
	return m, nil
}

func saveSnapshot(m map[string]snapRow) error {
	if m == nil {
		m = map[string]snapRow{}
	}
	_, err := hostCall("fleet.storage.put", map[string]any{"key": "snapshot", "value": m})
	return err
}

func hostCall(method string, params any) (json.RawMessage, error) {
	ch := make(chan hostReply, 1)
	mu.Lock()
	id := nextHost
	nextHost++
	pending[id] = ch
	mu.Unlock()

	b, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
		"params":  params,
		"id":      id,
	})
	if err != nil {
		mu.Lock()
		delete(pending, id)
		mu.Unlock()
		return nil, err
	}
	outMu.Lock()
	fmt.Fprintf(os.Stdout, "%s\n", b)
	outMu.Unlock()

	select {
	case reply := <-ch:
		if reply.err != "" {
			return nil, fmt.Errorf("%s", reply.err)
		}
		if len(reply.result) == 0 {
			return json.RawMessage("null"), nil
		}
		return reply.result, nil
	case <-time.After(30 * time.Second):
		mu.Lock()
		delete(pending, id)
		mu.Unlock()
		return nil, fmt.Errorf("host call timeout")
	}
}

func reply(id any, result any) {
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "result": result, "id": id})
	outMu.Lock()
	fmt.Fprintf(os.Stdout, "%s\n", b)
	outMu.Unlock()
}

func replyErr(id any, msg string) {
	b, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"error":   map[string]any{"code": -32000, "message": msg},
		"id":      id,
	})
	outMu.Lock()
	fmt.Fprintf(os.Stdout, "%s\n", b)
	outMu.Unlock()
}

func asInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case float64:
		return int64(n), true
	case int64:
		return n, true
	case int:
		return int64(n), true
	case json.Number:
		i, err := n.Int64()
		return i, err == nil
	default:
		return 0, false
	}
}
