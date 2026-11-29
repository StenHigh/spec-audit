package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
)

const markdownProfile = "requirements/1;goldmark/1.8.6;protocol/1"

var requirementID = regexp.MustCompile(`^REQ-[A-Z0-9]+-[0-9]{3,}$`)
var requirementHeading = regexp.MustCompile(`^(REQ-[A-Z0-9]+-[0-9]{3,}) — (.+)$`)

type Requirement struct {
	ID           string           `json:"id"`
	Title        string           `json:"title"`
	Condition    string           `json:"condition"`
	Statement    string           `json:"statement"`
	Verification string           `json:"verification"`
	ContentHash  string           `json:"content_hash"`
	Source       Citation         `json:"source"`
	Accepted     *AcceptedDetails `json:"accepted,omitempty"`
}

func (req Requirement) containsSource(citation Citation) bool {
	sources := []Citation{req.Source}
	if req.Accepted != nil {
		sources = req.Accepted.Citations
	}
	for _, source := range sources {
		if citation.Path == source.Path && citation.LineStart >= source.LineStart && citation.LineEnd <= source.LineEnd {
			return true
		}
	}
	return false
}

// SpecQuestion is a question to the owner of the specification (tool-spec §68): declared by a `### Q-…` block in a
// normative spec file, it names what the text leaves open and the norms it touches. It is a fact about the TZ, not a verdict.
type SpecQuestion struct {
	ID             string              `json:"id"`
	Title          string              `json:"title"`
	Text           string              `json:"text"`
	Requirements   []string            `json:"requirements"`
	Source         Citation            `json:"source"`
	ReferenceNorms []QuestionReference `json:"reference_norms,omitempty"`
}

// QuestionReference identifies a neighboring norm without making it an audited requirement (§84).
type QuestionReference struct {
	ID     string   `json:"id"`
	Title  string   `json:"title"`
	Source Citation `json:"source"`
}

var questionHeading = regexp.MustCompile(`^(Q-[A-Z0-9]+-[0-9]{3,}) — (.+)$`)

func parseRequirements(path string, source []byte) ([]Requirement, error) {
	reqs, _, err := parseSpec(path, source)
	return reqs, err
}

// emptyHeadingPositions retains the source location Goldmark omits for empty ATX headings.
type emptyHeadingPositions struct {
	parser.BlockParser
	offsets map[*ast.Heading]int
}

func (p emptyHeadingPositions) Open(parent ast.Node, reader text.Reader, context parser.Context) (ast.Node, parser.State) {
	_, segment := reader.PeekLine()
	node, state := p.BlockParser.Open(parent, reader, context)
	if heading, ok := node.(*ast.Heading); ok && heading.Lines().Len() == 0 {
		p.offsets[heading] = segment.Start
	}
	return node, state
}

// parseSpec reads the declared blocks of one spec file: REQ norms (§4) and Q questions (§68) share the block rules.
func parseSpec(path string, source []byte) ([]Requirement, []SpecQuestion, error) {
	result, questions := []Requirement{}, []SpecQuestion{}
	if !utf8.Valid(source) {
		return result, questions, fmt.Errorf("Markdown не UTF-8: %s", path)
	}
	// Run our position-recording wrapper just before Goldmark's default ATX parser (priority 600).
	positions := emptyHeadingPositions{parser.NewATXHeadingParser(), make(map[*ast.Heading]int)}
	tree := goldmark.New(goldmark.WithExtensions(extension.GFM),
		goldmark.WithParserOptions(parser.WithBlockParsers(util.Prioritized(positions, 599)))).Parser().Parse(text.NewReader(source))
	lines := strings.Split(strings.TrimSuffix(string(source), "\n"), "\n")
	lineAt := func(pos int) int { return bytes.Count(source[:pos], []byte("\n")) + 1 }
	for node := tree.FirstChild(); node != nil; node = node.NextSibling() {
		heading, ok := node.(*ast.Heading)
		if !ok || heading.Lines().Len() != 1 {
			continue
		}
		segment := heading.Lines().At(0)
		// Like the core pilot: use raw source ranges, not Segment.Value's synthetic bytes.
		label := strings.TrimSpace(string(source[segment.Start:segment.Stop]))
		pattern, kind := requirementHeading, "требования"
		switch {
		case strings.HasPrefix(label, "REQ-"):
		case strings.HasPrefix(label, "Q-"):
			pattern, kind = questionHeading, "вопроса"
		default:
			continue
		}
		match := pattern.FindStringSubmatch(label)
		if heading.Level != 3 || match == nil {
			return nil, nil, fmt.Errorf("неверный заголовок %s: %s:%d", kind, path, lineAt(segment.Start))
		}
		id, start, end := match[1], lineAt(segment.Start), len(lines)
		req := Requirement{ID: id, Title: match[2]}
		question := SpecQuestion{ID: id, Title: match[2], Requirements: []string{}}
		norms := ""
		fields := map[string]*string{"Условие:": &req.Condition, "Требование:": &req.Statement, "Проверка:": &req.Verification}
		required := []string{"Условие:", "Требование:", "Проверка:"}
		if kind == "вопроса" {
			fields, required = map[string]*string{"Вопрос:": &question.Text, "Нормы:": &norms}, []string{"Вопрос:"}
		}
		for sibling := node.NextSibling(); sibling != nil; sibling = sibling.NextSibling() {
			if next, ok := sibling.(*ast.Heading); ok && next.Level <= 3 {
				offset := positions.offsets[next]
				if next.Lines().Len() > 0 {
					offset = next.Lines().At(0).Start
				}
				end = lineAt(offset) - 1
				break
			}
			paragraph, ok := sibling.(*ast.Paragraph)
			if !ok {
				continue
			} // fences, blockquotes, nested examples cannot declare fields.
			hasField, hasContinuation := false, false
			for i := 0; i < paragraph.Lines().Len(); i++ {
				part := paragraph.Lines().At(i)
				line := strings.TrimSuffix(strings.TrimSuffix(string(source[part.Start:part.Stop]), "\n"), "\r")
				matched := false
				for prefix, value := range fields {
					if !strings.HasPrefix(line, prefix) {
						continue
					}
					matched, hasField = true, true
					body := strings.TrimSpace(strings.TrimPrefix(line, prefix))
					if *value != "" || body == "" {
						return nil, nil, fmt.Errorf("повторное/пустое поле %s в %s", prefix, id)
					}
					*value = body
				}
				if !matched && strings.TrimSpace(line) != "" {
					hasContinuation = true
				}
			}
			if hasField && hasContinuation {
				return nil, nil, fmt.Errorf("многострочное поле в %s; отделите пояснение пустой строкой", id)
			}
		}
		for _, name := range required {
			if *fields[name] == "" {
				return nil, nil, fmt.Errorf("нет поля %s в %s", name, id)
			}
		}
		for end > start && strings.TrimSpace(lines[end-1]) == "" {
			end--
		}
		quote, err := lineQuote(source, start, end)
		if err != nil {
			return nil, nil, err
		}
		if kind == "вопроса" {
			for _, ref := range strings.Split(norms, ",") {
				if ref = strings.TrimSpace(ref); ref != "" {
					if !requirementID.MatchString(ref) {
						return nil, nil, fmt.Errorf("неверный ID нормы %q в %s", ref, id)
					}
					question.Requirements = append(question.Requirements, ref)
				}
			}
			question.Source = Citation{path, start, end, quote}
			questions = append(questions, question)
			continue
		}
		payload, _ := json.Marshal([]string{req.ID, req.Title, req.Condition, req.Statement, req.Verification})
		req.ContentHash, req.Source = digest(payload), Citation{path, start, end, quote}
		result = append(result, req)
	}
	return result, questions, nil
}

func assignRequirements(m *Manifest) error {
	if len(m.Requirements) > 512 {
		return errors.New("не более 512 требований")
	}
	sort.Slice(m.Requirements, func(i, j int) bool { return m.Requirements[i].ID < m.Requirements[j].ID })
	ids := map[string]bool{}
	all := []string{}
	for _, req := range m.Requirements {
		if ids[req.ID] {
			return errors.New("повторный requirement ID")
		}
		ids[req.ID] = true
		all = append(all, req.ID)
	}
	if len(m.Config.Scopes) == 0 && len(all) > 0 {
		if len(all) > 64 {
			return errors.New("более 64 требований: задайте явные scope")
		}
		m.Config.Scopes = []Scope{{ID: "all", Focus: "Все объявленные требования", Requirements: all}}
	}
	assigned := map[string]bool{}
	for _, scope := range m.Config.Scopes {
		unknown, duplicate := []string{}, []string{}
		for _, id := range scope.Requirements {
			switch {
			case !ids[id]:
				unknown = append(unknown, id)
			case assigned[id]:
				duplicate = append(duplicate, id)
			default:
				assigned[id] = true
			}
		}
		if len(unknown) > 0 || len(duplicate) > 0 {
			// tool-spec §22.2: after an acceptance that changed IDs, name the scope and the IDs so the host can fix `scopes`.
			return fmt.Errorf("scope %s: неизвестные ID %v; повторно назначенные %v", scope.ID, idList(unknown), idList(duplicate))
		}
	}
	if len(assigned) != len(ids) {
		unassigned := []string{}
		for _, id := range all {
			if !assigned[id] {
				unassigned = append(unassigned, id)
			}
		}
		return fmt.Errorf("не распределены по scope: %v", idList(unassigned))
	}
	return nil
}

// idList keeps diagnostics readable: sorted, at most scopeErrorIDs entries.
const scopeErrorIDs = 64

func idList(ids []string) []string {
	sort.Strings(ids)
	if len(ids) > scopeErrorIDs {
		ids = append(ids[:scopeErrorIDs:scopeErrorIDs], "…")
	}
	return ids
}

func initConfig(path string) error {
	// O_EXCL rejects an existing file AND a dangling symlink. Never mkdir in the audited tree.
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, writeErr := f.WriteString(defaultConfig)
	closeErr := f.Close()
	if writeErr != nil {
		return writeErr
	}
	return closeErr
}

// scopeAdvisoryRequirements — рекомендуемый максимум норм на scope (tool-spec 20.1). Основание: 18 норм на 50 файлов
// прошли сравнительный run без затруднений, 49 норм на 2509 файлов заняли 27–36 минут и 0,5–0,6 M токенов на роль;
// 64 остаётся жёстким пределом §6. Эвристика по двум замерам, не измеренная граница качества.
const scopeAdvisoryRequirements = 24

// scopeAdvisories names every scope above the recommendation; the binary never splits norms itself (§6).
func scopeAdvisories(m Manifest) []string {
	advisories := []string{}
	for _, scope := range m.Config.Scopes {
		if len(scope.Requirements) > scopeAdvisoryRequirements && strings.TrimSpace(scope.OversizeReason) != "" {
			slog.Debug("scope выше рекомендации по явной причине", "scope", scope.ID, "requirements", len(scope.Requirements), "reason", scope.OversizeReason)
			continue
		}
		if len(scope.Requirements) > scopeAdvisoryRequirements {
			advisories = append(advisories, fmt.Sprintf("scope %s: %d норм, %d файлов; §6: слишком большой scope требует осознанного деления (рекомендация ≤ %d норм)",
				scope.ID, len(scope.Requirements), len(m.Files), scopeAdvisoryRequirements))
			slog.Warn("scope содержит много норм", "scope", scope.ID, "requirements", len(scope.Requirements), "files", len(m.Files), "advisory", scopeAdvisoryRequirements)
		}
	}
	return advisories
}

// indexSummary is `index CONFIG summary` (tool-spec §32.1): the index answer with counts and IDs instead of the
// requirement and file bodies; everything else — advisories, freshness, accepted, scopes — as in `index`.
func indexSummary(cfg Config) (any, error) {
	full, err := indexConfig(cfg)
	if err != nil {
		return nil, err
	}
	index := full.(map[string]any)
	requirements, files := index["requirements"].([]Requirement), index["files"].([]SourceFile)
	ids := []string{}
	for _, req := range requirements {
		ids = append(ids, req.ID)
	}
	delete(index, "requirements")
	delete(index, "files")
	// tool-spec §37.2: the accepted journal stays in the full answer; the summary keeps head and the package count.
	if accepted, ok := index["accepted"].(*AcceptedSummary); ok && accepted != nil {
		brief := map[string]any{"head": accepted.Head, "history_total": len(accepted.History), "last_deferred": []string{}, "last_rejected": []string{}}
		if n := len(accepted.History); n > 0 {
			last := accepted.History[n-1].Decision
			brief["last_deferred"], brief["last_rejected"] = decidedCandidates(last, "defer"), decidedCandidates(last, "reject")
		}
		index["accepted"] = brief
	}
	index["requirements_total"], index["active_ids"], index["files_total"], index["scopes"] = len(requirements), ids, len(files), cfg.Scopes
	slog.Debug("index: сводка", "requirements", len(requirements), "files", len(files))
	return index, nil
}

func indexConfig(cfg Config) (any, error) {
	m, err := snapshot(cfg)
	if err != nil {
		return nil, err
	}
	basis := "declared_requirements_only"
	if m.Accepted != nil {
		basis = "accepted_requirements_only"
	}
	index := map[string]any{"snapshot_id": m.SnapshotID, "profile": m.Profile, "requirements": m.Requirements, "files": m.Files,
		"completeness_basis": basis, "semantic_completeness_proven": false, "accepted": m.Accepted,
		"project_root": filepath.Clean(cfg.ProjectRoot)}
	if m.Accepted != nil {
		// tool-spec §26.1: snapshot refuses a stale accepted index, so a successful index is fresh by construction.
		index["freshness"] = "fresh"
	}
	// tool-spec §28.1: the list is always present, empty when nothing is advised.
	index["advisories"] = append(scopeAdvisories(m), anchorAdvisories(cfg.ProjectRoot, m.Files, requirementAnchorSources(m.Requirements))...)
	return index, nil
}

func sourceDiagnostic(configPath string, cfg Config, err error) error {
	if err == nil {
		return nil
	}
	hint := ""
	var pathError *os.PathError
	if errors.As(err, &pathError) {
		hint = "; проверьте выбранный путь CONFIG и доступность источника"
		if cfg.External != nil {
			if releasedSnapshotSources(cfg) {
				hint = "; временные источники штатно освобождены; сохранённые результаты доступны без нового импорта. Новый анализ требует точного входа"
			} else {
				hint += ". Для нового внешнего анализа восстановите точный вход: external check CONFIG AUDIT_INPUT, затем external import CONFIG AUDIT_INPUT из исходного CONFIG; используйте рабочий CONFIG из ответа. См. external-start.md в установленном skill"
			}
		}
	}
	return fmt.Errorf("CONFIG %q (project_root %q): %w%s", configPath, cfg.ProjectRoot, err, hint)
}

// tool-spec §26.2: a norm that names a section anchor (A-NNN, §N.N…) the snapshot's spec files never define may rest on
// a section outside scope. The check is a reading aid: mentions in prose do not count as definitions.
var (
	anchorRE        = regexp.MustCompile(`\bA-\d{2,4}\b|§\s?\d+(?:\.\d+)*[A-Za-zА-Яа-я]?`)
	anchorDefinedRE = regexp.MustCompile(`^\s*(?:#{1,6}\s+|[*-]\s+|\|\s*)?(?:\*\*)?(A-\d{2,4}|\d+(?:\.\d+)*[A-Za-zА-Яа-я]?)(?:\*\*)?(?:[\s:.)|*]|$)`)
)

type anchorSource struct {
	ID    string
	Texts []string
}

func requirementAnchorSources(reqs []Requirement) []anchorSource {
	sources := []anchorSource{}
	for _, req := range reqs {
		texts := []string{req.Condition, req.Statement, req.Verification}
		if req.Accepted != nil {
			texts = append(append(texts, req.Accepted.Exceptions...), req.Accepted.Unresolved...)
		}
		sources = append(sources, anchorSource{req.ID, texts})
	}
	return sources
}

func candidateAnchorSources(candidates []legacyCandidate) []anchorSource {
	sources := []anchorSource{}
	for _, candidate := range candidates {
		sources = append(sources, anchorSource{candidate.ID, append(append([]string{candidate.Condition, candidate.Statement}, candidate.Exceptions...), candidate.Unresolved...)})
	}
	return sources
}

// anchorRangeRE matches «A-051–A-055»; anchorRangeKeys expands the inner anchors the plain regexp cannot see (§39.2).
var anchorRangeRE = regexp.MustCompile(`\bA-(\d{2,4})\s?[–—-]\s?A-(\d{2,4})\b`)

func anchorRangeKeys(line string) []string {
	keys := []string{}
	for _, match := range anchorRangeRE.FindAllStringSubmatch(line, -1) {
		from, err1 := strconv.Atoi(match[1])
		to, err2 := strconv.Atoi(match[2])
		if err1 != nil || err2 != nil || to <= from || to-from > 64 {
			continue
		}
		for n := from + 1; n < to; n++ {
			keys = append(keys, fmt.Sprintf("A-%0*d", len(match[1]), n))
		}
	}
	return keys
}

// anchorKey normalizes a matched anchor: A-NNN stays as is, §1.6.10A becomes 1.6.10A.
func anchorKey(anchor string) string {
	return strings.TrimSpace(strings.TrimPrefix(anchor, "§"))
}

func anchorAdvisories(projectRoot string, files []SourceFile, sources []anchorSource) []string {
	named := map[string]bool{}
	for _, source := range sources {
		for _, text := range source.Texts {
			for _, anchor := range anchorRE.FindAllString(text, -1) {
				named[anchorKey(anchor)] = true
			}
		}
	}
	if len(named) == 0 {
		return []string{}
	}
	defined := map[string]bool{}
	root, err := os.OpenRoot(projectRoot)
	if err != nil {
		slog.Debug("index: spec-файл пропущен", "path", projectRoot, "error", err.Error())
		return []string{}
	}
	defer root.Close()
	for _, file := range files {
		if file.Kind != "spec" {
			continue
		}
		data, err := readRoot(root, file.Path, maxFile)
		if err != nil {
			slog.Debug("index: spec-файл пропущен", "path", file.Path, "error", err.Error())
			continue
		}
		for _, line := range strings.Split(string(data), "\n") {
			if match := anchorDefinedRE.FindStringSubmatch(line); match != nil && named[match[1]] {
				defined[match[1]] = true
			}
		}
	}
	advisories := []string{}
	total := 0
	for _, source := range sources {
		missing := []string{}
		seen := map[string]bool{}
		for _, text := range source.Texts {
			for _, anchor := range anchorRE.FindAllString(text, -1) {
				key := anchorKey(anchor)
				if defined[key] || seen[key] {
					continue
				}
				seen[key] = true
				missing = append(missing, strings.TrimSpace(anchor))
			}
		}
		if len(missing) > 0 {
			total += len(missing)
			advisories = append(advisories, fmt.Sprintf("%s: якоря %s не определены в spec-файлах snapshot (source_set+references); норма может опираться на раздел вне scope", source.ID, strings.Join(missing, ", ")))
		}
	}
	if len(advisories) > 0 {
		slog.Debug("index: якоря вне snapshot", "requirements", len(advisories), "anchors", total)
	}
	return advisories
}

const defaultConfig = `version: 1
project_root: .
specs:
  paths: [specs]
  include: ['*.md']
code:
  paths: [src]
  exclude: ['*_test.go']
tests:
  paths: [tests]
reports_dir: .spec-audit/reports
runtime:
  kind: none
  timeout_seconds: 30
scopes: []
`

// AnchorEntry is one anchor of `anchors CONFIG` (tool-spec §33.1): where normative spec files mention it and where any
// spec file (normative or reference) defines it, so the host can hand the extractor exact reference lines.
type AnchorEntry struct {
	Anchor      string             `json:"anchor"`
	Nested      bool               `json:"nested,omitempty"` // named only by another anchor's definition, not by a normative file
	Mentions    []CitationRef      `json:"mentions"`
	Definitions []AnchorDefinition `json:"definitions"`
}

// AnchorDefinition is one defining range (tool-spec §33.1, §37.1): kind tells a glossary item or heading from a table
// row (coverage tables also start with "| A-NNN |"), references are the anchors the definition itself names.
type AnchorDefinition struct {
	Path       string   `json:"path"`
	LineStart  int      `json:"line_start"`
	LineEnd    int      `json:"line_end"`
	Kind       string   `json:"kind"` // heading | list | table | text
	References []string `json:"references"`
	Outside    bool     `json:"outside,omitempty"` // found in an extra path, not in the snapshot's spec files (§38.2)
}

type AnchorIndex struct {
	SnapshotFiles int           `json:"spec_files"`
	OutsideFiles  []string      `json:"outside_files"`
	Anchors       []AnchorEntry `json:"anchors"`
	Undefined     []string      `json:"undefined"`
}

// anchorIndex scans the spec files of CONFIG without the accepted index (it serves acceptance, which comes first).
// A definition runs from its line to the next blank line or next definition; a heading runs to the next heading.
func anchorIndex(cfg Config, extra []string) (AnchorIndex, error) {
	m, err := scanSnapshot(cfg)
	if err != nil {
		return AnchorIndex{}, err
	}
	root, err := os.OpenRoot(cfg.ProjectRoot)
	if err != nil {
		return AnchorIndex{}, err
	}
	defer root.Close()
	// tool-spec §38.2: extra directories or files under project_root supply definitions from outside the snapshot.
	known := map[string]bool{}
	for _, file := range m.Files {
		known[file.Path] = true
	}
	outside := []string{}
	for _, path := range extra {
		if filepath.IsAbs(path) || path != filepath.Clean(path) || strings.HasPrefix(path, "../") {
			return AnchorIndex{}, errors.New("дополнительный путь — относительный, под project_root")
		}
		info, err := root.Stat(path)
		if err != nil {
			return AnchorIndex{}, err
		}
		if !info.IsDir() {
			if !known[path] {
				outside = append(outside, path)
			}
			continue
		}
		err = fs.WalkDir(root.FS(), path, func(p string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if entry.Type()&os.ModeSymlink != 0 {
				return fmt.Errorf("символическая ссылка запрещена: %s", p)
			}
			if entry.Type().IsRegular() && strings.HasSuffix(p, ".md") && !known[p] {
				outside = append(outside, p)
			}
			return nil
		})
		if err != nil {
			return AnchorIndex{}, err
		}
	}
	sort.Strings(outside)
	entries := map[string]*AnchorEntry{}
	entry := func(key string) *AnchorEntry {
		if entries[key] == nil {
			entries[key] = &AnchorEntry{Anchor: key, Mentions: []CitationRef{}, Definitions: []AnchorDefinition{}}
		}
		return entries[key]
	}
	type located struct {
		path    string
		lines   []string
		outside bool
	}
	files := []located{}
	for _, path := range outside {
		data, err := readRoot(root, path, maxFile)
		if err != nil {
			return AnchorIndex{}, err
		}
		files = append(files, located{path, strings.Split(strings.TrimSuffix(string(data), "\n"), "\n"), true})
	}
	specFiles := 0
	for _, file := range m.Files {
		if file.Kind != "spec" {
			continue
		}
		specFiles++
		data, err := readRoot(root, file.Path, maxFile)
		if err != nil {
			return AnchorIndex{}, err
		}
		lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
		files = append(files, located{file.Path, lines, false})
		if file.Reference {
			continue
		}
		for i, line := range lines {
			for _, anchor := range append(anchorRE.FindAllString(line, -1), anchorRangeKeys(line)...) {
				e := entry(anchorKey(anchor))
				e.Mentions = append(e.Mentions, CitationRef{file.Path, i + 1, i + 1})
			}
		}
	}
	// Definitions are collected twice: for the anchors the normative files mention, then once more for the anchors
	// those definitions name (§38.2, one level), so the host sees where a nested reference leads.
	collect := func(wanted func(string) bool) {
		for _, file := range files {
			for i, line := range file.lines {
				match := anchorDefinedRE.FindStringSubmatch(line)
				if match == nil || !wanted(match[1]) {
					continue
				}
				heading := strings.HasPrefix(strings.TrimSpace(line), "#")
				end := i
				for j := i + 1; j < len(file.lines); j++ {
					next := strings.TrimSpace(file.lines[j])
					if heading && strings.HasPrefix(next, "#") || !heading && (next == "" || anchorDefinedRE.MatchString(file.lines[j])) {
						break
					}
					if next != "" {
						end = j
					}
				}
				kind := "text"
				switch trimmed := strings.TrimSpace(line); {
				case heading:
					kind = "heading"
				case strings.HasPrefix(trimmed, "|"):
					kind = "table"
				case strings.HasPrefix(trimmed, "*") || strings.HasPrefix(trimmed, "-"):
					kind = "list"
				}
				references, seen := []string{}, map[string]bool{match[1]: true}
				for _, l := range file.lines[i : end+1] {
					for _, anchor := range anchorRE.FindAllString(l, -1) {
						if k := anchorKey(anchor); !seen[k] {
							seen[k] = true
							references = append(references, k)
						}
					}
				}
				e := entry(match[1])
				e.Definitions = append(e.Definitions, AnchorDefinition{file.path, i + 1, end + 1, kind, references, file.outside})
			}
		}
	}
	collect(func(key string) bool { return entries[key] != nil })
	nested := map[string]bool{}
	for _, e := range entries {
		for _, d := range e.Definitions {
			for _, r := range d.References {
				if entries[r] == nil {
					nested[r] = true
				}
			}
		}
	}
	collect(func(key string) bool { return nested[key] })
	for key := range nested {
		entry(key).Nested = true
	}
	index := AnchorIndex{SnapshotFiles: specFiles, OutsideFiles: outside, Anchors: []AnchorEntry{}, Undefined: []string{}}
	for _, e := range entries {
		index.Anchors = append(index.Anchors, *e)
		if len(e.Definitions) == 0 {
			index.Undefined = append(index.Undefined, e.Anchor)
		}
	}
	sort.Slice(index.Anchors, func(i, j int) bool { return index.Anchors[i].Anchor < index.Anchors[j].Anchor })
	sort.Strings(index.Undefined)
	slog.Debug("anchors: индекс якорей", "spec_files", specFiles, "outside_files", len(outside), "anchors", len(index.Anchors), "nested", len(nested), "undefined", len(index.Undefined))
	return index, nil
}

// resolveQuestionReferences reads only selected reference sources and saves only definitions used by questions (§84).
// Arbitrary reference prose is not subjected to the declared requirement field rules.
func resolveQuestionReferences(m *Manifest, read func(string) ([]byte, error)) error {
	local, wanted := map[string]bool{}, map[string]bool{}
	for _, req := range m.Requirements {
		local[req.ID] = true
	}
	for _, q := range m.Questions {
		for _, id := range q.Requirements {
			if !local[id] {
				wanted[id] = true
			}
		}
	}
	definitions := map[string][]QuestionReference{}
	if len(wanted) > 0 {
		for _, file := range m.Files {
			if file.Kind != "spec" || !file.Reference {
				continue
			}
			data, err := read(file.Path)
			if err != nil {
				return err
			}
			if len(data) != file.Bytes || digest(data) != file.SHA256 {
				return fmt.Errorf("изменился справочный источник при проверке вопросов: %s", file.Path)
			}
			if !utf8.Valid(data) {
				continue
			} // Binary context cannot declare a Markdown heading.
			tree := goldmark.New(goldmark.WithExtensions(extension.GFM)).Parser().Parse(text.NewReader(data))
			for node := tree.FirstChild(); node != nil; node = node.NextSibling() {
				heading, ok := node.(*ast.Heading)
				if !ok || heading.Level != 3 || heading.Lines().Len() != 1 {
					continue
				}
				segment := heading.Lines().At(0)
				match := requirementHeading.FindStringSubmatch(strings.TrimSpace(string(data[segment.Start:segment.Stop])))
				if match == nil || !wanted[match[1]] {
					continue
				}
				line := bytes.Count(data[:segment.Start], []byte("\n")) + 1
				quote, err := lineQuote(data, line, line)
				if err != nil {
					return err
				}
				definitions[match[1]] = append(definitions[match[1]], QuestionReference{match[1], match[2], Citation{file.Path, line, line, quote}})
			}
		}
	}
	for i := range m.Questions {
		q := &m.Questions[i]
		q.ReferenceNorms = nil
		seen := map[string]bool{}
		for _, id := range q.Requirements {
			if local[id] || seen[id] {
				continue
			}
			seen[id] = true
			found := definitions[id]
			if len(found) > 1 {
				locations := []string{}
				for _, ref := range found {
					locations = append(locations, fmt.Sprintf("%s:%d", ref.Source.Path, ref.Source.LineStart))
				}
				return fmt.Errorf("вопрос %s (%s:%d): неоднозначное справочное определение %s: %s", q.ID, q.Source.Path, q.Source.LineStart, id, strings.Join(locations, ", "))
			}
			if len(found) == 1 {
				q.ReferenceNorms = append(q.ReferenceNorms, found[0])
			}
		}
	}
	if err := checkQuestions(*m); err != nil {
		return err
	}
	slog.Debug("[FIX] вопросы: ссылки проверены", "questions", len(m.Questions), "reference_ids", len(wanted))
	return nil
}

// checkQuestions rejects repeated questions and links without local or selected reference definitions (§68/84).
func checkQuestions(m Manifest) error {
	norms, seen := map[string]bool{}, map[string]bool{}
	for _, req := range m.Requirements {
		norms[req.ID] = true
	}
	for _, q := range m.Questions {
		if seen[q.ID] {
			return fmt.Errorf("повторный ID вопроса %s", q.ID)
		}
		seen[q.ID] = true
		references := map[string]bool{}
		for _, ref := range q.ReferenceNorms {
			references[ref.ID] = true
		}
		for _, id := range q.Requirements {
			if !norms[id] && !references[id] {
				return fmt.Errorf("вопрос %s (%s:%d): норма %s не найдена в specs или выбранных references", q.ID, q.Source.Path, q.Source.LineStart, id)
			}
		}
	}
	return nil
}
