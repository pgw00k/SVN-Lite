// 固定两个 SVN 快照端点，流式读取目录差异和直接子目录，不创建工作副本。
package app

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// 按等待输出的空闲时间设限，允许持续输出的大目录运行任意时长。
const DefaultDiffIdleTimeout = 2 * time.Minute

var errDiffIdle = errors.New("timed out waiting for SVN output")

type SVNDiffSource struct {
	Repository  string
	From, To    int64
	IdleTimeout time.Duration
}

func pinnedURL(repository string, revision int64) string {
	return repository + "@" + strconv.FormatInt(revision, 10)
}

func (s SVNDiffSource) target(job DiffJob) string {
	if job.Path == "" {
		return s.Repository
	}
	return repositoryURL(s.Repository, job.Path)
}

func streamChangesProgress(ctx context.Context, repository string, from, to int64, progress func(int64), consume func(Change) error) (int64, error) {
	source := SVNDiffSource{Repository: repository, From: from, To: to}
	var count int64
	err := source.Changes(ctx, DiffJob{}, func(ch Change) error {
		if err := consume(ch); err != nil {
			return err
		}
		count++
		if progress != nil && count%diffCommitEvery == 0 {
			progress(count)
		}
		return nil
	})
	if progress != nil {
		progress(count)
	}
	return count, err
}

func (s SVNDiffSource) Changes(ctx context.Context, job DiffJob, consume func(Change) error) error {
	if s.To < s.From {
		return fmt.Errorf("target revision %d is older than local revision %d; use reset", s.To, s.From)
	}
	base, err := url.Parse(s.Repository)
	if err != nil {
		return err
	}
	target := s.target(job)
	args := []string{"diff", "--summarize", "--xml"}
	if job.Shallow {
		args = append(args, "--depth", "immediates")
	}
	// 双 URL 语法按相同路径比较两个快照，避免 HEAD 前移或复制历史改变子目录的比较对象。
	args = append(args, pinnedURL(target, s.From), pinnedURL(target, s.To))
	return s.stream(ctx, args, xmlListing{"diff", "paths", "path"}, func(entry svnEntry) error {
		u, err := url.Parse(strings.TrimSpace(entry.Path))
		if err != nil {
			return fmt.Errorf("invalid changed URL %q: %w", entry.Path, err)
		}
		prefix := strings.TrimSuffix(base.Path, "/")
		if u.Scheme != base.Scheme || u.Host != base.Host || (u.Path != prefix && !strings.HasPrefix(u.Path, prefix+"/")) {
			return fmt.Errorf("changed path outside repository root: %s", entry.Path)
		}
		rel := strings.TrimPrefix(strings.TrimPrefix(u.Path, prefix), "/")
		// SVN 的纯属性变更可能标为 none。目录属性没有需要下载的文件内容。
		if entry.Kind == "dir" && (entry.Item == "none" || entry.Item == "modified") {
			if rel == "" {
				return nil
			}
			entry.Item = "modified"
		}
		if err := validateRel(rel); err != nil {
			return err
		}
		if job.Path != "" && rel != job.Path && !strings.HasPrefix(rel, job.Path+"/") {
			return fmt.Errorf("changed path %q outside Diff directory %q", rel, job.Path)
		}
		return consume(Change{Rel: rel, Item: entry.Item, Kind: entry.Kind})
	})
}

// 浅层 diff 不会列出只有后代发生变化的目录，必须从目标快照枚举直接子目录。
func (s SVNDiffSource) Directories(ctx context.Context, job DiffJob, consume func(string) error) error {
	args := []string{"list", "--xml", "--depth", "immediates", pinnedURL(s.target(job), s.To)}
	return s.stream(ctx, args, xmlListing{"lists", "list", "entry"}, func(entry svnEntry) error {
		if entry.Kind != "dir" {
			return nil
		}
		if strings.Contains(entry.Name, "/") || validateRel(entry.Name) != nil {
			return fmt.Errorf("invalid immediate SVN directory %q", entry.Name)
		}
		if job.Path != "" {
			return consume(job.Path + "/" + entry.Name)
		}
		return consume(entry.Name)
	})
}

type xmlListing struct{ Root, Container, Entry string }
type svnEntry struct {
	Path string `xml:",chardata"`
	Name string `xml:"name"`
	Item string `xml:"item,attr"`
	Kind string `xml:"kind,attr"`
}

// 读满根元素及其清单后仍检查 EOF；仅有 XML 声明或缺少清单都不能标记任务完成。
func (l xmlListing) decode(r io.Reader, consume func(svnEntry) error) (int64, error) {
	decoder := xml.NewDecoder(r)
	var count int64
	var depth int
	var root, container bool
	for {
		token, err := decoder.Token()
		if err == io.EOF {
			if !root || !container || depth != 0 {
				return count, io.ErrUnexpectedEOF
			}
			return count, nil
		}
		if err != nil {
			return count, err
		}
		switch v := token.(type) {
		case xml.StartElement:
			switch {
			case depth == 0 && !root && v.Name.Local == l.Root:
				root = true
			case depth == 1 && !container && v.Name.Local == l.Container:
				container = true
			case depth == 2 && v.Name.Local == l.Entry:
				var entry svnEntry
				if err := decoder.DecodeElement(&entry, &v); err != nil {
					return count, err
				}
				if err := consume(entry); err != nil {
					return count, &entryError{err}
				}
				count++
				continue
			default:
				return count, fmt.Errorf("unexpected SVN XML element <%s>", v.Name.Local)
			}
			depth++
		case xml.EndElement:
			depth--
		}
	}
}

// 本地路径或数据库错误单独返回，防止内容中的 EOF 等字样触发网络重试。
type entryError struct{ error }

type idleReader struct {
	io.Reader
	Timer   *time.Timer
	Timeout time.Duration
}

func (r idleReader) Read(p []byte) (int, error) {
	// 只计阻塞读，不把 SQLite 提交或用户启用的预下载耗时计为网络空闲。
	r.Timer.Reset(r.Timeout)
	n, err := r.Reader.Read(p)
	r.Timer.Stop()
	return n, err
}

func unexpectedEOF(err error) bool {
	return errors.Is(err, io.ErrUnexpectedEOF) || err != nil && strings.Contains(strings.ToLower(err.Error()), "unexpected eof")
}

func (s SVNDiffSource) stream(ctx context.Context, args []string, listing xmlListing, consume func(svnEntry) error) error {
	timeout := s.IdleTimeout
	if timeout <= 0 {
		timeout = DefaultDiffIdleTimeout
	}
	child, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	cmd := exec.CommandContext(child, "svn", append([]string{"--non-interactive"}, args...)...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	// 由 os/exec 并发排空 stderr，Wait 会等待读取结束。
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return err
	}
	idleErr := fmt.Errorf("%w after %s", errDiffIdle, timeout)
	timer := time.AfterFunc(timeout, func() { cancel(idleErr) })
	defer timer.Stop()
	count, parseErr := listing.decode(idleReader{stdout, timer, timeout}, consume)
	var localErr *entryError
	local := errors.As(parseErr, &localErr)
	if local || (parseErr != nil && !unexpectedEOF(parseErr)) {
		_ = cmd.Process.Kill()
	}
	// stdout 已结束但进程还未退出时也设限，截断时尽量保留真实退出码和服务端报错。
	timer.Reset(timeout)
	waitErr := cmd.Wait()
	timer.Stop()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if local {
		return localErr.error
	}
	if context.Cause(child) == idleErr {
		parseErr = idleErr
	}
	if parseErr == nil && waitErr == nil {
		return nil
	}
	msg := strings.TrimSpace(stderr.String())
	return &DiffStreamError{
		Command: args[0], Parsed: count, ExitCode: cmd.ProcessState.ExitCode(), Stderr: msg, ParseErr: parseErr, WaitErr: waitErr,
		Retryable: retryableSVNFailure(parseErr, waitErr, msg, ctx.Err()),
	}
}
