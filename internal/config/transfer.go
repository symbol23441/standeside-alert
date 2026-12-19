package config

// transfer.go moves a whole configuration set in and out of the directory as
// one ZIP archive: the export a page offers as 完整导出 and 脱敏导出, and the
// import that replaces the set with the archive's contents after a preview.
//
// The archive is flat: transfer.json (a manifest), the four set files, and the
// templates under templates/. Nothing else is accepted — an unexpected entry
// is an error, which is what keeps a hostile archive from naming paths outside
// the set ("../x" never matches an accepted name).
//
// A redacted archive drops every value a channel declares Secret, the
// web_token from settings.json, and the whole value of the declared
// variables that carry credentials without being marked Secret: a custom
// webhook URL usually hides its token in the path or query, and an exec
// command can put tokens or passwords in its arguments, so neither survives
// partial editing. The URL values that remain (a server address, say) lose
// their userinfo (user:pass@host). What is left is the configuration's
// shape — names, types, topics, chat ids, server addresses, rules,
// templates — and an import of it turns the channels whose required
// credentials are gone off, with the preview naming what to fill in. Full
// export, or copying the directory, is how credentials travel.
//
// Import reports what the change does to the sender's retry queues before it
// happens: an instance whose type or parameters change, or that the set no
// longer has, is Affected — its queued messages would go somewhere the
// operator has not confirmed. Spec: a queue is inherited only for a channel
// whose configuration and target are both unchanged; cleaning the affected
// backlog wants a count and a confirmation, which is the web layer's job.

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"standeside-alert/internal/channel"
	"standeside-alert/internal/postproc"
)

// TransferFormat is the archive layout version readArchive accepts. A higher
// number is a future layout: refused, so an old program never misreads a new
// archive.
const TransferFormat = 1

// transferApp is the manifest's app field, the program the archive is for.
const transferApp = "alert"

// transfer.json, the manifest every archive carries.
const manifestName = "transfer.json"

// Caps on an archive a page uploads: a configuration set is a few kilobytes,
// so anything near these bounds is not one.
const (
	maxArchiveBytes     = 16 << 20 // the whole archive
	maxArchiveFileBytes = 8 << 20  // one entry
	maxArchiveFiles     = 1000     // one entry per template, plus five fixed files
)

// transferManifest is transfer.json.
type transferManifest struct {
	Format     int       `json:"format"`
	App        string    `json:"app"`
	ExportedAt time.Time `json:"exported_at"`
	Redacted   bool      `json:"redacted"`
}

// ChannelChange is one channel instance an import or restore affects: its
// queued messages would not go where they were queued for. Kind is "changed"
// (the instance is still there, its type or parameters are not what they were)
// or "removed" (the set no longer has it). A rename alone, or an enabled
// flag flip, changes neither where messages go nor what they are, so neither
// is a change here.
type ChannelChange struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
	Kind string `json:"kind"` // "changed" | "removed"
}

// TransferChannel is one channel instance named by an import: the credentials
// it is missing (a sanitized archive, an environment that does not supply
// them), and whether the import will disable it for that reason.
type TransferChannel struct {
	ID      int      `json:"id"`
	Name    string   `json:"name"`
	Type    string   `json:"type"`
	Missing []string `json:"missing,omitempty"`
	Disable bool     `json:"disable,omitempty"`
}

// ImportPreview is what importing an archive would do: what the package
// holds, what the import would disable for missing credentials, and what it
// would do to the sender's retry queues and aggregate state.
type ImportPreview struct {
	Format     int       `json:"format"`
	App        string    `json:"app"`
	ExportedAt time.Time `json:"exported_at"`
	Redacted   bool      `json:"redacted"`

	Channels   int `json:"channels"`
	Rules      int `json:"rules"`
	Aggregates int `json:"aggregates"`
	Templates  int `json:"templates"`

	// MissingCredentials lists the instances that have neither the config
	// value nor an environment value for at least one required variable.
	// Disable says the import would turn the instance off — a redacted
	// archive's missing credential is a fact, not a mistake to keep enabled.
	MissingCredentials []TransferChannel `json:"missing_credentials"`

	// Affected is the instances whose retry queue the import would drop.
	Affected []ChannelChange `json:"affected"`
	// AggregatesReset names the aggregate rules whose state is cleared:
	// changed, or gone from the package. New rules are not listed; they
	// never had a state.
	AggregatesReset []string `json:"aggregates_reset"`
}

// ImportReport is what an applied import did, the same facts the preview
// offered, recomputed under the store's lock from the set that was there.
type ImportReport struct {
	Redacted        bool              `json:"redacted"`
	Disabled        []TransferChannel `json:"disabled"`
	Affected        []ChannelChange   `json:"affected"`
	AggregatesReset []string          `json:"aggregates_reset"`
}

// RestorePreview is what restoring a backup would do, the same facts an
// import preview offers for its package.
type RestorePreview struct {
	Name    string    `json:"name"`
	Time    time.Time `json:"time"`
	Summary string    `json:"summary"`

	Channels   int `json:"channels"`
	Rules      int `json:"rules"`
	Aggregates int `json:"aggregates"`
	Templates  int `json:"templates"`

	Affected        []ChannelChange `json:"affected"`
	AggregatesReset []string        `json:"aggregates_reset"`
}

// ExportArchive returns the set on disk as a ZIP archive. Redacted drops the
// credentials (see the file comment): what remains is a configuration's
// shape, safe to show, and an import of it disables the channels whose
// required credentials are gone.
func (s *Store) ExportArchive(redacted bool) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sb, err := readSet(s.dir)
	if err != nil {
		return nil, err
	}
	if redacted {
		if sb, err = redactSet(sb); err != nil {
			return nil, err
		}
	}
	return buildArchive(sb, redacted)
}

// buildArchive writes sb as the ZIP bytes, with a manifest marking whether
// the bytes were redacted.
func buildArchive(sb setBytes, redacted bool) ([]byte, error) {
	man, err := marshalJSON(transferManifest{
		Format:     TransferFormat,
		App:        transferApp,
		ExportedAt: time.Now().UTC().Truncate(time.Second),
		Redacted:   redacted,
	})
	if err != nil {
		return nil, err
	}
	files := []struct {
		name string
		data []byte
	}{
		{manifestName, man},
		{settingsName, sb.settings},
		{channelsName, sb.channels},
		{rulesName, sb.rules},
		{aggregatesName, sb.aggregates},
	}
	for _, name := range sortedTemplates(sb.templates) {
		files = append(files, struct {
			name string
			data []byte
		}{
			templatesName + "/" + name, []byte(sb.templates[name]),
		})
	}
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, f := range files {
		w, err := zw.CreateHeader(&zip.FileHeader{
			Name:     f.name,
			Method:   zip.Deflate,
			Modified: time.Now().UTC(),
		})
		if err != nil {
			return nil, err
		}
		if _, err := w.Write(f.data); err != nil {
			return nil, err
		}
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// readArchive parses an uploaded archive: the manifest, the four set files,
// and the templates. Anything else in it — an unexpected name, a duplicate, a
// path that leaves the set — is an error naming the entry.
func readArchive(data []byte) (transferManifest, setBytes, error) {
	var man transferManifest
	var sb setBytes
	if len(data) == 0 {
		return man, sb, fmt.Errorf("the archive is empty")
	}
	if len(data) > maxArchiveBytes {
		return man, sb, fmt.Errorf("the archive is larger than %d bytes", maxArchiveBytes)
	}
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return man, sb, fmt.Errorf("not a readable ZIP archive: %v", err)
	}
	if len(zr.File) > maxArchiveFiles {
		return man, sb, fmt.Errorf("the archive holds %d entries, more than the %d a configuration archive can have", len(zr.File), maxArchiveFiles)
	}
	templates := map[string]string{}
	seen := map[string]bool{}
	for _, f := range zr.File {
		name := f.Name
		if strings.HasSuffix(name, "/") {
			continue // a directory entry carries no bytes
		}
		if seen[name] {
			return man, sb, fmt.Errorf("duplicate archive entry %q", name)
		}
		seen[name] = true
		data, err := readZipFile(f)
		if err != nil {
			return man, sb, err
		}
		switch {
		case name == manifestName:
			dec := json.NewDecoder(bytes.NewReader(data))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&man); err != nil {
				return man, sb, fmt.Errorf("%s: %v", manifestName, err)
			}
		case name == settingsName:
			sb.settings = data
		case name == channelsName:
			sb.channels = data
		case name == rulesName:
			sb.rules = data
		case name == aggregatesName:
			sb.aggregates = data
		case strings.HasPrefix(name, templatesName+"/"):
			tname := strings.TrimPrefix(name, templatesName+"/")
			if !postproc.ValidTemplateName(tname) {
				return man, sb, fmt.Errorf("%q is not a valid template file name", name)
			}
			templates[tname] = string(data)
		default:
			return man, sb, fmt.Errorf("unexpected file %q in the archive", name)
		}
	}
	if !seen[manifestName] {
		return man, sb, fmt.Errorf("the archive has no %s", manifestName)
	}
	if man.Format != TransferFormat {
		return man, sb, fmt.Errorf("unsupported transfer format %d (want %d)", man.Format, TransferFormat)
	}
	for _, name := range []string{settingsName, channelsName, rulesName, aggregatesName} {
		if len(sbField(sb, name)) == 0 {
			return man, sb, fmt.Errorf("%s is missing or empty in the archive", name)
		}
	}
	sb.templates = templates
	return man, sb, nil
}

// readZipFile reads one archive entry, refusing one that inflates beyond the
// per-file cap: a small archive that unzips huge is nobody's configuration.
func readZipFile(f *zip.File) ([]byte, error) {
	rc, err := f.Open()
	if err != nil {
		return nil, fmt.Errorf("%s: %v", f.Name, err)
	}
	defer rc.Close()
	data, err := io.ReadAll(io.LimitReader(rc, maxArchiveFileBytes+1))
	if err != nil {
		return nil, fmt.Errorf("%s: %v", f.Name, err)
	}
	if len(data) > maxArchiveFileBytes {
		return nil, fmt.Errorf("%s is larger than %d bytes", f.Name, maxArchiveFileBytes)
	}
	return data, nil
}

// redactSet returns sb with the credentials gone: every value a channel
// declares Secret, the whole value of the variables that carry credentials
// without being declared Secret (droppedVars), the settings' web_token, and
// the userinfo of the URL values that stay. The channels and their other
// values are untouched, so an import sees the same set minus its
// credentials.
func redactSet(sb setBytes) (setBytes, error) {
	out := sb
	var settings Settings
	dec := json.NewDecoder(bytes.NewReader(sb.settings))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&settings); err != nil {
		return out, fmt.Errorf("settings.json: %v", err)
	}
	settings.WebToken = nil
	b, err := marshalJSON(settings)
	if err != nil {
		return out, err
	}
	out.settings = b

	channels, nextID, err := parseChannels(sb.channels)
	if err != nil {
		return out, err
	}
	for i, c := range channels {
		for k, v := range c.Config {
			if dropValue(c.Type, k) {
				delete(c.Config, k)
				continue
			}
			if stripped, ok := stripURLUserinfo(v); ok {
				c.Config[k] = stripped
			}
		}
		channels[i] = c
	}
	b, err = marshalJSON(channelFile{NextID: nextID, Channels: channels})
	if err != nil {
		return out, err
	}
	out.channels = b
	return out, nil
}

// droppedVars names the declared variables redaction removes whole even
// though the declaration does not mark them Secret: their value carries
// credentials inside a larger string, and no partial edit — a query stripped
// here, a flag kept there — can prove the rest is inert. The declarations
// stay the source of truth: a name here only drops values on a channel
// whose declaration actually lists it.
var droppedVars = map[string]bool{
	"ALERT_WEBHOOK_URL":  true, // the webhook's token usually lives in the URL's path or query
	"ALERT_EXEC_COMMAND": true, // the command line can embed tokens or passwords in its arguments
}

// dropValue reports whether a channel of typ must lose the value it holds
// for name: the declaration marks the variable Secret, or the variable is
// known to carry credentials however it is filled. An unknown type or name
// keeps its value — parseChannels already refused both.
func dropValue(typ, name string) bool {
	vars, ok := channel.Vars(typ)
	if !ok {
		return false
	}
	for _, v := range vars {
		if v.Name == name {
			return v.Secret || droppedVars[name]
		}
	}
	return false
}

// stripURLUserinfo removes user:password@ from a value that parses as a URL
// and carries it, reporting whether it changed anything. A value that does
// not parse as a URL (a bare token, say) is returned as it is.
func stripURLUserinfo(v string) (string, bool) {
	u, err := url.Parse(v)
	if err != nil || u.User == nil {
		return v, false
	}
	u.User = nil
	return u.String(), true
}

// disableMissing turns off every channel that has neither its config value
// nor an environment value for a required variable — what importing a
// sanitized archive does to the channels it stripped credentials from. The
// returned list names them, with the variables they are missing.
func disableMissing(sb setBytes, getenv func(string) string) (setBytes, []TransferChannel, error) {
	channels, nextID, err := parseChannels(sb.channels)
	if err != nil {
		return sb, nil, err
	}
	var disabled []TransferChannel
	for i, c := range channels {
		missing := MissingRequired(c, getenv)
		if len(missing) == 0 {
			continue
		}
		off := false
		c.Enabled = &off
		channels[i] = c
		disabled = append(disabled, TransferChannel{
			ID: c.ID, Name: c.Name, Type: c.Type, Missing: missing, Disable: true,
		})
	}
	b, err := marshalJSON(channelFile{NextID: nextID, Channels: channels})
	if err != nil {
		return sb, disabled, err
	}
	sb.channels = b
	return sb, disabled, nil
}

// ImportPreview reads an archive, validates the set it carries against its
// own staged templates, and reports what importing it would do — counts,
// channels a sanitized package would disable, and the impact on the retry
// queues and the aggregate state of the set in use now. Nothing is written.
func (s *Store) ImportPreview(data []byte, getenv func(string) string) (*ImportPreview, error) {
	man, sb, err := readArchive(data)
	if err != nil {
		return nil, err
	}
	snap, err := compileStaged(sb)
	if err != nil {
		return nil, err
	}
	p := &ImportPreview{
		Format:     man.Format,
		App:        man.App,
		ExportedAt: man.ExportedAt,
		Redacted:   man.Redacted,
		Channels:   len(snap.Channels),
		Rules:      len(snap.Rules),
		Templates:  len(snap.Templates),
	}
	if n, err := aggregateCount(snap.Aggregates); err != nil {
		return nil, err
	} else {
		p.Aggregates = n
	}
	for _, c := range snap.Channels {
		missing := MissingRequired(c, getenv)
		if len(missing) == 0 {
			continue
		}
		p.MissingCredentials = append(p.MissingCredentials, TransferChannel{
			ID: c.ID, Name: c.Name, Type: c.Type, Missing: missing, Disable: man.Redacted,
		})
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p.Affected = DiffChannels(s.snap.Channels, snap.Channels)
	p.AggregatesReset = DiffAggregates(s.snap.Aggregates, snap.Aggregates)
	return p, nil
}

// Import replaces the whole set with the archive's contents, the way Save
// works: staged, validated in full, the current set kept as one backup
// version, then swapped in. baseDigest must still match the disk — the same
// conflict rule a page save has. In a redacted archive's case, channels
// missing a required credential are saved disabled first. The report says
// what that did and which queues the change affects.
func (s *Store) Import(data []byte, baseDigest string, getenv func(string) string) (ImportReport, error) {
	man, sb, err := readArchive(data)
	if err != nil {
		return ImportReport{}, err
	}
	var report ImportReport
	report.Redacted = man.Redacted
	if man.Redacted {
		var disabled []TransferChannel
		if sb, disabled, err = disableMissing(sb, getenv); err != nil {
			return report, err
		}
		report.Disabled = disabled
	}
	channels, _, err := parseChannels(sb.channels)
	if err != nil {
		return report, err
	}
	rules, err := postproc.Entries(sb.rules)
	if err != nil {
		return report, fmt.Errorf("rules.json: %v", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	report.Affected = DiffChannels(s.snap.Channels, channels)
	if report.AggregatesReset, err = DiffAggregatesErr(s.snap.Aggregates, sb.aggregates); err != nil {
		return report, err
	}
	summary := fmt.Sprintf("import %d channels, %d rules", len(channels), len(rules))
	if man.Redacted {
		summary += " (sanitized)"
	}
	if err := s.applyLocked(sb, summary, baseDigest); err != nil {
		return report, err
	}
	return report, nil
}

// RestorePreview reads a backup, validates its set, and reports what
// restoring it would do. Nothing is written.
func (s *Store) RestorePreview(name string) (*RestorePreview, error) {
	if !backupNameRe.MatchString(name) {
		return nil, fmt.Errorf("%q is not a backup name", name)
	}
	dir := filepath.Join(s.dir, backupsName, name)
	sb, err := loadSet(dir)
	if err != nil {
		return nil, fmt.Errorf("backup %s: %v", name, err)
	}
	snap, err := compileStaged(sb)
	if err != nil {
		return nil, fmt.Errorf("backup %s: %v", name, err)
	}
	p := &RestorePreview{
		Name:      name,
		Channels:  len(snap.Channels),
		Rules:     len(snap.Rules),
		Templates: len(snap.Templates),
		Summary:   backupSummary(dir),
		Time:      backupTime(dir, name),
	}
	if n, err := aggregateCount(snap.Aggregates); err != nil {
		return nil, err
	} else {
		p.Aggregates = n
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p.Affected = DiffChannels(s.snap.Channels, snap.Channels)
	p.AggregatesReset = DiffAggregates(s.snap.Aggregates, snap.Aggregates)
	return p, nil
}

// RestoreWithImpact puts a backup back and reports, under the same lock the
// apply runs in, which channel queues the change affects and which aggregate
// rules reset — the facts the web layer needs to clean up after the operator
// confirmed. baseDigest must still match the disk, like a save.
func (s *Store) RestoreWithImpact(name, baseDigest string) ([]ChannelChange, []string, error) {
	if !backupNameRe.MatchString(name) {
		return nil, nil, fmt.Errorf("%q is not a backup name", name)
	}
	sb, err := loadSet(filepath.Join(s.dir, backupsName, name))
	if err != nil {
		return nil, nil, fmt.Errorf("backup %s: %v", name, err)
	}
	channels, _, err := parseChannels(sb.channels)
	if err != nil {
		return nil, nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	affected := DiffChannels(s.snap.Channels, channels)
	reset, err := DiffAggregatesErr(s.snap.Aggregates, sb.aggregates)
	if err != nil {
		return nil, nil, err
	}
	if err := s.applyLocked(sb, "before restoring "+name, baseDigest); err != nil {
		return nil, nil, err
	}
	return affected, reset, nil
}

// DiffChannels compares two sets' channel instances by id. An instance whose
// type or any parameter differs is "changed"; one the next set does not have
// is "removed". These are exactly the instances whose retry queue an import
// or restore does not inherit. The name and the enabled flag are display and
// pause state: neither moves a queued message's target, so neither counts.
func DiffChannels(current, next []Channel) []ChannelChange {
	byID := make(map[int]Channel, len(next))
	for _, c := range next {
		byID[c.ID] = c
	}
	var out []ChannelChange
	for _, c := range current {
		n, ok := byID[c.ID]
		switch {
		case !ok:
			out = append(out, ChannelChange{ID: c.ID, Name: c.Name, Kind: "removed"})
		case n.Type != c.Type || !sameStrings(c.Config, n.Config):
			out = append(out, ChannelChange{ID: c.ID, Name: c.Name, Kind: "changed"})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	if out == nil {
		out = []ChannelChange{}
	}
	return out
}

func sameStrings(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

// DiffAggregates names the aggregate rules whose state a switch from current
// to next clears: a rule whose definition changed under a name it already
// had, and a rule next does not have. Rules are matched by unique name and
// compared by their full definition, so a rename is a removal plus an
// addition — both reset. A nil answer means nothing resets.
func DiffAggregates(current, next []byte) []string {
	names, err := DiffAggregatesErr(current, next)
	if err != nil {
		return nil // the caller validated both sides; this is informational
	}
	return names
}

// DiffAggregatesErr is DiffAggregates for a caller that wants a malformed
// array reported instead of skipped.
func DiffAggregatesErr(current, next []byte) ([]string, error) {
	cur, err := aggregateDefs(current)
	if err != nil {
		return nil, err
	}
	nx, err := aggregateDefs(next)
	if err != nil {
		return nil, err
	}
	var out []string
	for name, def := range nx {
		if prev, ok := cur[name]; !ok {
			continue // a new rule has no state to clear
		} else if prev != def {
			out = append(out, name)
		}
	}
	for name := range cur {
		if _, ok := nx[name]; !ok {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out, nil
}

// aggregateCount is how many rules an aggregates.json array holds.
func aggregateCount(data []byte) (int, error) {
	var entries []json.RawMessage
	if err := json.Unmarshal(data, &entries); err != nil {
		return 0, fmt.Errorf("aggregates.json: %v", err)
	}
	return len(entries), nil
}

// aggregateDefs maps an aggregates.json array's rules by name, each to its
// compacted definition, so whitespace does not make two equal rules differ.
func aggregateDefs(data []byte) (map[string]string, error) {
	var entries []json.RawMessage
	if err := json.Unmarshal(data, &entries); err != nil {
		return nil, fmt.Errorf("aggregates.json: %v", err)
	}
	out := make(map[string]string, len(entries))
	for i, raw := range entries {
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(raw, &obj); err != nil {
			return nil, fmt.Errorf("aggregates.json: rule %d: %v", i+1, err)
		}
		var name string
		if v, ok := obj["name"]; ok {
			json.Unmarshal(v, &name)
		}
		if name == "" {
			name = fmt.Sprintf("#%d", i+1)
		}
		var compact bytes.Buffer
		if err := json.Compact(&compact, raw); err != nil {
			return nil, fmt.Errorf("aggregates.json: rule %d: %v", i+1, err)
		}
		out[name] = compact.String()
	}
	return out, nil
}

// compileStaged validates a set the way applyLocked does, in a temporary
// directory a caller never sees: the templates the set carries are staged
// next to its rules, so a template the rules name is checked too.
func compileStaged(sb setBytes) (*Snapshot, error) {
	staging, err := os.MkdirTemp("", "alert-config-check-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(staging)
	staged, err := writeSetTo(staging, sb)
	if err != nil {
		return nil, err
	}
	return compileSet(staged, filepath.Join(staging, templatesName))
}

// backupSummary is the change summary a backup's meta.json records, "" when
// there is none.
func backupSummary(dir string) string {
	var m backupMeta
	if data, err := os.ReadFile(filepath.Join(dir, "meta.json")); err == nil {
		if json.Unmarshal(data, &m) == nil {
			return m.Summary
		}
	}
	return ""
}

// backupTime is when a backup was taken: its meta.json's time, else the
// timestamp in its directory name, else zero.
func backupTime(dir, name string) time.Time {
	var m backupMeta
	if data, err := os.ReadFile(filepath.Join(dir, "meta.json")); err == nil {
		if json.Unmarshal(data, &m) == nil {
			if t, err := time.Parse(time.RFC3339, m.Time); err == nil {
				return t
			}
		}
	}
	if t, err := time.Parse(backupStamp, name); err == nil {
		return t
	}
	return time.Time{}
}
