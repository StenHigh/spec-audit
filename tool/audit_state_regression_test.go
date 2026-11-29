//go:build darwin || linux

package main

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
)

func TestIncrementalRequiresCurrentDecisionBasis(t *testing.T) {
	for _, form := range []string{"v1", "v2", "v3"} {
		t.Run(form, func(t *testing.T) {
			config, base, batch := reviewedFixture(t, false)
			var decision any
			switch form {
			case "v1":
				decision = reviewInput(t, config)
			case "v2":
				decision = reviewV2Input(t, config, "decision-1", "mapper")
			case "v3":
				decision = reviewV3Input(t, config, "decision-1", "mapper")
			}
			path := filepath.Join(base, "decision.json")
			writeFixture(t, path, legacyMarshal(t, decision))
			runOK(t, "review", config, "review", path)
			runOK(t, "plan", config, "review")

			task := batch.Tasks[0]
			runOK(t, "retry", config, "review", task.TaskID)
			task.Attempt++
			result := filepath.Join(base, "retry.json")
			writeFixture(t, result, legacyMarshal(t, sampleResult(t, task, filepath.Join(base, "source"))))
			runOK(t, "submit", config, "review", task.TaskID, result)

			status := runOK(t, "status", config, "review").(Status)
			if !status.DeliveryComplete || status.HostReviewComplete {
				t.Fatal("новая попытка доставлена, но прежнее решение устарело", status)
			}
			for _, args := range [][]string{{"plan", config, "review"}, {"prepare", config, "next", "since", "review"}} {
				if _, err := execute(args); err == nil || !strings.Contains(err.Error(), "основание решения") {
					t.Errorf("%s: ожидается отказ переноса со старым основанием, получено %v", args[0], err)
				}
			}
		})
	}
}

func TestOverviewReportsInvalidRunHistory(t *testing.T) {
	for _, file := range []string{"raw", "tool-versions.json"} {
		t.Run(file, func(t *testing.T) {
			config, base, batch := reviewedFixture(t, false)
			runOK(t, "review", config, "review", writeReviewInput(t, base, reviewInput(t, config)))
			runOK(t, "prepare", config, "older")
			before := runOK(t, "overview", config).(Overview)
			if before.Scopes[0].Decided == nil {
				t.Fatal("решённый run должен быть на карте")
			}
			if file == "raw" {
				raw := filepath.Join(base, "runs/review/results", batch.Tasks[0].TaskID+"-attempt-1.json")
				if err := os.Remove(raw); err != nil {
					t.Fatal(err)
				}
			} else {
				writeFixture(t, filepath.Join(base, "runs/review", file), []byte("{\n"))
			}
			view := runOK(t, "overview", config).(Overview)
			scope := view.Scopes[0]
			if scope.Runs != 2 || scope.Latest == nil || scope.Latest.RunID != "older" || scope.Decided != nil || !strings.Contains(scope.Error, "run review") {
				t.Fatalf("карта должна назвать повреждённый run и показать доступную историю: %+v", scope)
			}
			out := filepath.Join(base, "corpus.html")
			runOK(t, "corpus", out, config)
			if !strings.Contains(string(readFixture(t, out)), "run review") {
				t.Fatal("диагностика повреждённой истории отсутствует на карте")
			}
		})
	}
}

func TestPublishedDriftCountsMatchOverview(t *testing.T) {
	config, base, _ := reviewedFixture(t, false)
	runOK(t, "review", config, "review", writeReviewInput(t, base, reviewInput(t, config)))
	runOK(t, "report", config, "review")
	source := filepath.Join(base, "source/go.mod")
	writeFixture(t, source, append(readFixture(t, source), []byte("\n// unrelated comment\n")...))
	got := publicationView(t, filepath.Join(base, "site"), config)
	want := runOK(t, "overview", config).(Overview)
	if want.Scopes[0].Drift == nil || !want.Scopes[0].Drift.Current || got.Scopes[0].Decided.Freshness != "stale" {
		t.Fatal("фикстура должна менять snapshot без дрейфа цитат")
	}
	if !reflect.DeepEqual(got.Scopes[0].Drift, want.Scopes[0].Drift) || got.Totals.StaleScopes != want.Totals.StaleScopes || got.Totals.Drifted != want.Totals.Drifted || got.Totals.Unchecked != want.Totals.Unchecked {
		t.Fatalf("счётчики публикации расходятся с overview: publish=%+v overview=%+v", got.Totals, want.Totals)
	}
}

func TestCarriedContradictionKeepsCodeProvenance(t *testing.T) {
	for _, concur := range []string{"both", "redteam"} {
		t.Run(concur, func(t *testing.T) {
			checkCarriedContradiction(t, concur)
		})
	}
}

func checkCarriedContradiction(t *testing.T, concur string) {
	t.Helper()
	config, base, batch := reviewedFixture(t, false)
	host := reviewV2Input(t, config, "decision-base", "both")
	defect := ""
	for _, v := range host.Verdicts {
		if v.Implementation == "contradicted" {
			defect = v.RequirementID
			break
		}
	}
	if defect == "" {
		t.Fatal("в фикстуре должна быть противоречащая норма")
	}

	// Supporting context is adopted into the host's evidence but cannot
	// become a contradiction hint when the host carries the verdict.
	for _, task := range batch.Tasks {
		if task.Role != "redteam" {
			continue
		}
		runOK(t, "retry", config, "review", task.TaskID)
		task.Attempt++
		result := sampleResult(t, task, filepath.Join(base, "source"))
		for i := range result.Assessments {
			a := &result.Assessments[i]
			if a.RequirementID == defect {
				a.Implementation = "supported"
				module := readFixture(t, filepath.Join(base, "source/go.mod"))
				quote, err := lineQuote(module, 1, 1)
				if err != nil {
					t.Fatal(err)
				}
				a.Code[0] = Citation{Path: "go.mod", LineStart: 1, LineEnd: 1, Quote: quote}
			}
		}
		path := filepath.Join(base, "redteam-retry.json")
		writeFixture(t, path, legacyMarshal(t, result))
		runOK(t, "submit", config, "review", task.TaskID, path)
	}
	host = reviewV2Input(t, config, "decision-base", "both")
	for i := range host.Verdicts {
		if host.Verdicts[i].RequirementID == defect {
			host.Verdicts[i].Concur = concur
		}
	}
	decision := filepath.Join(base, "base-decision.json")
	writeFixture(t, decision, legacyMarshal(t, host))
	runOK(t, "review", config, "review", decision)
	before := runOK(t, "overview", config).(Overview).ContradictedCode
	if len(before) != 1 || before[0].Path != "source.go" {
		t.Fatalf("до переноса только противоречащая цитата: %+v", before)
	}

	const next = "z-carried"
	batch = runOK(t, "prepare", config, next, "since", "review").(TaskBatch)
	for _, task := range batch.Tasks {
		path := filepath.Join(base, "next-"+task.TaskID+".json")
		writeFixture(t, path, legacyMarshal(t, sampleResult(t, task, filepath.Join(base, "source"))))
		runOK(t, "submit", config, next, task.TaskID, path)
	}
	draft := runOK(t, "draft", config, next).(ReviewDecisionV3)
	draft.Reviewer, draft.Summary = "host", "Перенос и переоценка"
	latest := runOK(t, "review", config, next).(ReviewContext)
	for i := range draft.Verdicts {
		v := &draft.Verdicts[i]
		if v.Concur == "carried" {
			continue
		}
		for _, a := range latest.Entries[0].Result.Assessments {
			if a.RequirementID == v.RequirementID {
				v.Specification, v.Implementation, v.Assertion, v.Concur, v.Statement = a.Specification, a.Implementation, a.Assertion, "mapper", a.Statement
			}
		}
	}
	draft.Counts = countVerdicts(baseVerdicts(draft.Verdicts))
	writeFixture(t, decision, legacyMarshal(t, draft))
	runOK(t, "review", config, next, decision)
	want := before[0]
	want.RunID = next
	check := func() {
		t.Helper()
		after := runOK(t, "overview", config).(Overview).ContradictedCode
		if !reflect.DeepEqual(after, []ContradictedCitation{want}) {
			t.Fatalf("после переноса сохранилась только доказанная координата: %+v", after)
		}
	}
	run, err := os.OpenRoot(filepath.Join(base, "runs", next))
	if err != nil {
		t.Fatal(err)
	}
	defer run.Close()
	manifestBytes := readFixture(t, filepath.Join(base, "runs", next, "manifest.json"))
	var manifest Manifest
	if err := strictJSON(manifestBytes, &manifest); err != nil {
		t.Fatal(err)
	}
	evidence := manifest.Incremental.ContradictionCode[defect]
	if concur == "both" {
		if len(evidence.Adopted) != 1 || len(evidence.Other) != 0 {
			t.Fatal("принятая цитата должна храниться по индексу", evidence)
		}
		manifest.Incremental.ContradictionCode[defect] = ContradictionEvidence{Adopted: []int{1_000_000}}
		if err := writeJSON(run, "manifest.json", manifest, 0400); err != nil {
			t.Fatal(err)
		}
		if scope := runOK(t, "overview", config).(Overview).Scopes[0]; !strings.Contains(scope.Error, "contradiction_code") {
			t.Fatal("корпус не должен доверять индексу за пределами сохранённых цитат", scope.Error)
		}
		manifest.Incremental.ContradictionCode = nil
		if err := writeJSON(run, "manifest.json", manifest, 0400); err != nil {
			t.Fatal(err)
		}
		check() // Старый manifest восстанавливает координату из исходного решения.
	} else {
		if len(evidence.Adopted) != 0 || len(evidence.Other) != 1 || evidence.Other[0].Path != "source.go" {
			t.Fatal("непринятая цитата роли остаётся отдельной подсказкой", evidence)
		}
		manifest.Incremental.ContradictionCode[defect] = ContradictionEvidence{Adopted: []int{}, Other: []Citation{{Path: "source_test.go", LineStart: 1, LineEnd: 1, Quote: "// из группы tests"}}}
		if err := writeJSON(run, "manifest.json", manifest, 0400); err != nil {
			t.Fatal(err)
		}
		if scope := runOK(t, "overview", config).(Overview).Scopes[0]; !strings.Contains(scope.Error, "contradiction_code") {
			t.Fatal("цитата другой группы не является кодом", scope.Error)
		}
	}
	if err := atomicWrite(run, "manifest.json", manifestBytes, 0400); err != nil {
		t.Fatal(err)
	}
	// A portable store can contain only the carried run.
	if err := os.Rename(filepath.Join(base, "runs/review"), filepath.Join(base, "prior-run")); err != nil {
		t.Fatal(err)
	}
	check()
	hits := elsewhereHits(elsewhereIndex([]string{config}), "mapper", "contradicted", []Citation{{Path: want.Path, LineStart: 1, LineEnd: 1}})
	if len(hits) != 1 || hits[0].RequirementID != defect || hits[0].RunID != next {
		t.Fatalf("соседняя область видит перенесённое противоречие: %+v", hits)
	}
	if concur == "redteam" {
		source := filepath.Join(base, "source/source.go")
		writeFixture(t, source, append([]byte("// Сдвиг строк прежней подсказки.\n"), readFixture(t, source)...))
		batch := runOK(t, "prepare", config, "later", "since", next).(TaskBatch)
		if batch.Incremental.KnownDefects != 1 {
			t.Fatal("непринятая цитата не входит в основание решения", batch.Incremental)
		}
		var later Manifest
		if err := strictJSON(readFixture(t, filepath.Join(base, "runs/later/manifest.json")), &later); err != nil {
			t.Fatal(err)
		}
		if evidence := later.Incremental.ContradictionCode[defect]; len(evidence.Adopted)+len(evidence.Other) != 0 {
			t.Fatal("изменившаяся цитата не должна оставаться подсказкой", evidence)
		}
	}
}

func TestIncrementalBaselineReadWhileWriterHoldsLock(t *testing.T) {
	config, base, _ := reviewedFixture(t, false)
	runOK(t, "review", config, "review", writeReviewInput(t, base, reviewInput(t, config)))
	path := filepath.Join(base, "runs/.review.lock")
	lock, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	if _, err := execute([]string{"plan", config, "review"}); err == nil || !strings.Contains(err.Error(), "занят активной операцией") {
		t.Fatalf("активная операция блокирует чтение основания: %v", err)
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	runOK(t, "plan", config, "review")
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("plan читает архивный run без создания файла блокировки", err)
	}
}
