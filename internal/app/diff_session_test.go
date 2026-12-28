// 用单连接 SQLite 和可控的 SVN 流模拟中断，验证检查点、目录重试和进程重启。
package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"testing"
	"time"
)

const testDiffRepo = "https://example.test/repo"

type scriptedDiff struct {
	changes func(DiffJob, func(Change) error) error
	list    func(DiffJob, func(string) error) error
}

func (d scriptedDiff) Changes(_ context.Context, job DiffJob, emit func(Change) error) error {
	return d.changes(job, emit)
}

func (d scriptedDiff) Directories(_ context.Context, job DiffJob, emit func(string) error) error {
	if d.list == nil {
		return fmt.Errorf("unexpected directory listing: %+v", job)
	}
	return d.list(job, emit)
}

func openTestSession(t *testing.T, stage string, source DiffSource, retries int) DiffSession {
	t.Helper()
	l, err := openLocalDB(stage)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(l.close)
	opts := UpdateOptions{DiffRetries: retries, RetryDelay: time.Nanosecond}
	return DiffSession{Store: DiffStore{l.db}, Source: source, Options: opts, Report: newProgressReporter(opts)}
}

func assertDiffState(t *testing.T, s DiffSession, wantPhase string, wantCount, wantJobs int) {
	t.Helper()
	var phase string
	var saved, jobs int
	if err := s.Store.DB.QueryRow(`SELECT phase,raw_paths,(SELECT COUNT(*) FROM diff_jobs) FROM update_session`).Scan(&phase, &saved, &jobs); err != nil {
		t.Fatal(err)
	}
	if phase != wantPhase || saved != wantCount || jobs != wantJobs {
		t.Fatalf("phase=%s, raw_paths=%d, jobs=%d; want %s, %d, %d", phase, saved, jobs, wantPhase, wantCount, wantJobs)
	}
}

func TestDiffCheckpointSplitAndResume(t *testing.T) {
	// 模拟现场第 2920 条后 EOF。第二个子目录连续失败，重启后不能再访问已完成的第一个子目录。
	const interruptedAt = 2920
	stage := t.TempDir()
	interrupted := &DiffStreamError{Parsed: interruptedAt, ParseErr: io.ErrUnexpectedEOF, Retryable: true}
	var calls []DiffJob
	emitFiles := func(emit func(Change) error) error {
		for i := 0; i < interruptedAt; i++ {
			if err := emit(Change{fmt.Sprintf("A/%04d", i), "modified", "file"}); err != nil {
				return err
			}
		}
		return nil
	}
	source := scriptedDiff{
		changes: func(job DiffJob, emit func(Change) error) error {
			calls = append(calls, job)
			switch job.Path {
			case "":
				if job.Shallow {
					return emit(Change{"new", "added", "dir"})
				}
				if err := emitFiles(emit); err != nil {
					return err
				}
				return interrupted
			case "A":
				return emitFiles(emit)
			case "B":
				return interrupted
			default:
				return fmt.Errorf("unexpected task: %+v", job)
			}
		},
		list: func(job DiffJob, emit func(string) error) error {
			for _, name := range []string{"A", "B", "new"} {
				if err := emit(name); err != nil {
					return err
				}
			}
			return nil
		},
	}
	s := openTestSession(t, stage, source, 1)
	var checkpoints int
	s.Prefetch = func() error {
		// 事务关闭后才允许预取重新使用唯一的数据库连接。
		if _, err := s.Store.Count(); err != nil {
			t.Fatal(err)
		}
		checkpoints++
		if checkpoints == 1 {
			if _, err := s.Store.DB.Exec(`UPDATE pending_changes SET download_status='STAGED' WHERE path='A/0000'`); err != nil {
				t.Fatal(err)
			}
		}
		return nil
	}
	n, err := s.Run(context.Background(), testDiffRepo, 1, 3)
	if !errors.Is(err, interrupted) || n != interruptedAt+1 || checkpoints != 2*(interruptedAt/diffCommitEvery) {
		t.Fatalf("count=%d, checkpoints=%d, err=%v", n, checkpoints, err)
	}
	want := []DiffJob{{}, {"", true}, {"A", false}, {"B", false}, {"B", true}}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("attempts %+v, want %+v", calls, want)
	}
	assertDiffState(t, s, "diff_incomplete", interruptedAt+1, 1)
	if err := s.Store.DB.Close(); err != nil {
		t.Fatal(err)
	}

	var resumed []DiffJob
	source.changes = func(job DiffJob, emit func(Change) error) error {
		resumed = append(resumed, job)
		return emit(Change{"B/done", "modified", "file"})
	}
	source.list = func(job DiffJob, emit func(string) error) error { return nil }
	s = openTestSession(t, stage, source, 0)
	for run := 0; run < 2; run++ {
		n, err = s.Run(context.Background(), testDiffRepo, 1, 3)
		if n != interruptedAt+2 || err != nil {
			t.Fatalf("resume %d: n=%d err=%v", run, n, err)
		}
	}
	if !reflect.DeepEqual(resumed, []DiffJob{{"B", true}}) {
		t.Fatalf("unnecessary replay: %+v", resumed)
	}
	assertDiffState(t, s, "diff_complete", interruptedAt+2, 0)
	var status string
	if err := s.Store.DB.QueryRow(`SELECT download_status FROM pending_changes WHERE path='A/0000'`).Scan(&status); err != nil || status != "STAGED" {
		t.Fatalf("lost staged record: %q, %v", status, err)
	}
	if _, err := s.Run(context.Background(), testDiffRepo, 1, 4); err == nil {
		t.Fatal("changed saved target")
	}
}

func TestDiffRestartAfterCheckpoint(t *testing.T) {
	stage := t.TempDir()
	s := openTestSession(t, stage, scriptedDiff{}, 0)
	if _, err := s.Store.Initialize(testDiffRepo, 1, 3); err != nil {
		t.Fatal(err)
	}
	changes := make([]Change, diffCommitEvery)
	for i := range changes {
		changes[i] = Change{fmt.Sprintf("file-%d", i), "modified", "file"}
	}
	if _, err := s.Store.Save(DiffJob{}, changes); err != nil {
		t.Fatal(err)
	}
	// 不执行 Split 或 Complete，模拟检查点提交后进程直接退出。
	if err := s.Store.DB.Close(); err != nil {
		t.Fatal(err)
	}
	s = openTestSession(t, stage, scriptedDiff{}, 0)
	if complete, err := s.Store.Initialize(testDiffRepo, 1, 3); err != nil || complete {
		t.Fatalf("complete=%t, err=%v", complete, err)
	}
	job, err := s.Store.Next()
	if err != nil || job != (DiffJob{Shallow: true}) {
		t.Fatalf("resume job: %+v, %v", job, err)
	}
	assertDiffState(t, s, "diff_incomplete", diffCommitEvery, 1)
}

func TestLegacySessionAndTruncatedList(t *testing.T) {
	source := scriptedDiff{
		changes: func(job DiffJob, emit func(Change) error) error {
			if !job.Shallow || job.Path != "" {
				return fmt.Errorf("unexpected task %+v", job)
			}
			return emit(Change{"a", "added", "file"})
		},
		list: func(job DiffJob, emit func(string) error) error {
			if err := emit("part"); err != nil {
				return err
			}
			return &DiffStreamError{ParseErr: io.ErrUnexpectedEOF, Retryable: true}
		},
	}
	s := openTestSession(t, t.TempDir(), source, 0)
	if _, err := s.Store.DB.Exec(`INSERT INTO update_session VALUES(1,?,1,3,'diff_incomplete',1,'','')`, testDiffRepo); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Store.DB.Exec(`INSERT INTO pending_changes(path,item,kind) VALUES('old','deleted','file')`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Run(context.Background(), testDiffRepo, 1, 3); err == nil {
		t.Fatal("accepted partial list")
	}
	assertDiffState(t, s, "diff_incomplete", 2, 1)
	job, err := s.Store.Next()
	if err != nil || job != (DiffJob{Shallow: true}) {
		t.Fatalf("lost parent job: %+v, %v", job, err)
	}
}

func TestDiffStopsOnLocalOrPermanentError(t *testing.T) {
	for _, cause := range []error{errors.New("local store: unexpected EOF"), &DiffStreamError{Stderr: "E170001", ParseErr: io.ErrUnexpectedEOF}} {
		var calls int
		s := openTestSession(t, t.TempDir(), scriptedDiff{changes: func(DiffJob, func(Change) error) error { calls++; return cause }}, 10)
		_, err := s.Run(context.Background(), testDiffRepo, 1, 3)
		if !errors.Is(err, cause) || calls != 1 {
			t.Fatalf("attempts=%d error=%v", calls, err)
		}
		assertDiffState(t, s, "diff_incomplete", 0, 1)
	}
}

func TestDiffCancellationStopsBackoff(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var calls int
	s := openTestSession(t, t.TempDir(), scriptedDiff{changes: func(DiffJob, func(Change) error) error {
		calls++
		time.AfterFunc(20*time.Millisecond, cancel)
		return &DiffStreamError{Retryable: true}
	}}, 10)
	s.Options.RetryDelay = time.Minute
	_, err := s.Run(ctx, testDiffRepo, 1, 3)
	if !errors.Is(err, context.Canceled) || calls != 1 {
		t.Fatalf("attempts=%d error=%v", calls, err)
	}
}

func TestEffectiveChangesAfterReplay(t *testing.T) {
	s := openTestSession(t, t.TempDir(), scriptedDiff{}, 0)
	if _, err := s.Store.Save(DiffJob{}, []Change{
		{"x", "deleted", "dir"}, {"x/child", "deleted", "file"}, {"x", "added", "file"},
		{"x0", "added", "file"}, {"x.", "deleted", "file"}, {"目录_%", "added", "dir"},
		{"目录_%/文", "added", "file"}, {"目录_a/文", "modified", "file"}, {"props", "modified", "dir"},
	}); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := s.Store.DB.QueryRow(effectiveChangesSQL).Scan(&n); err != nil || n != 5 {
		t.Fatalf("operations=%d, err=%v", n, err)
	}
}
