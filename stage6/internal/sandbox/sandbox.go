package sandbox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// SafePath 解析并验证 userPath 严格位于 rootDir 之内，
// 使用 filepath.Abs + filepath.EvalSymlinks 防御 `../` 路径穿越与软链接逃逸。
func SafePath(rootDir, userPath string) (string, error) {
	if strings.TrimSpace(rootDir) == "" {
		return "", errors.New("sandbox: rootDir cannot be empty")
	}
	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		return "", fmt.Errorf("sandbox: abs root: %w", err)
	}
	realRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		return "", fmt.Errorf("sandbox: eval root symlinks: %w", err)
	}

	target := userPath
	if !filepath.IsAbs(target) {
		target = filepath.Join(realRoot, target)
	}
	absTarget, err := filepath.Abs(target)
	if err != nil {
		return "", fmt.Errorf("sandbox: abs target: %w", err)
	}

	realTarget, err := filepath.EvalSymlinks(absTarget)
	if err != nil {
		// 若文件尚不存在，则回退校验其父目录是否越界（避免创建新文件时误拦截）。
		if errors.Is(err, os.ErrNotExist) {
			parentReal, perr := filepath.EvalSymlinks(filepath.Dir(absTarget))
			if perr != nil {
				return "", fmt.Errorf("sandbox: eval parent symlinks: %w", perr)
			}
			realTarget = filepath.Join(parentReal, filepath.Base(absTarget))
		} else {
			return "", fmt.Errorf("sandbox: eval target symlinks: %w", err)
		}
	}

	rel, err := filepath.Rel(realRoot, realTarget)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("sandbox security: path %q escapes allowed root %q", userPath, rootDir)
	}
	return realTarget, nil
}

// CommandExecutor 实现受限命令执行沙箱：
// 1. 命令允许列表（禁止任意可执行文件）；
// 2. 参数数组直传 exec.CommandContext（严禁 sh -c 字符串拼接防注入）；
// 3. 最小环境变量白名单（剥离 LLM_API_KEY 等敏感凭证）；
// 4. 工作目录限制、超时与输出字节上限。
type CommandExecutor struct {
	AllowedBins []string
	WorkDir     string
	Timeout     time.Duration
	MaxOutput   int
	AllowedEnv  []string
}

// NewCommandExecutor 创建默认最小权限命令沙箱。
func NewCommandExecutor(workDir string, allowedBins ...string) *CommandExecutor {
	return &CommandExecutor{
		AllowedBins: allowedBins,
		WorkDir:     workDir,
		Timeout:     10 * time.Second,
		MaxOutput:   16 * 1024,
		AllowedEnv:  []string{"PATH", "HOME", "LANG", "LC_ALL"},
	}
}

// Run 安全执行允许列表内的命令。
func (e *CommandExecutor) Run(ctx context.Context, bin string, args ...string) (string, error) {
	baseBin := filepath.Base(bin)
	if !slices.Contains(e.AllowedBins, baseBin) && !slices.Contains(e.AllowedBins, bin) {
		return "", fmt.Errorf("sandbox security: command %q is not in allowlist %v", bin, e.AllowedBins)
	}
	// 禁止用户通过路径斜杠指定任意目录中的同名二进制，除非显式在白名单。
	if strings.ContainsRune(bin, filepath.Separator) && !slices.Contains(e.AllowedBins, bin) {
		return "", fmt.Errorf("sandbox security: explicit path binary %q denied", bin)
	}

	execCtx, cancel := context.WithTimeout(ctx, e.Timeout)
	defer cancel()

	cmd := exec.CommandContext(execCtx, bin, args...)
	cmd.Dir = e.WorkDir
	cmd.Env = filterEnv(os.Environ(), e.AllowedEnv)

	var out cappedBuffer
	out.limit = e.MaxOutput
	cmd.Stdout = &out
	cmd.Stderr = &out

	err := cmd.Run()
	if err != nil {
		return out.String(), fmt.Errorf("sandbox: command %q failed: %w", bin, err)
	}
	return out.String(), nil
}

// FilterEnv 仅保留白名单环境变量，防止 LLM_API_KEY 等密钥泄漏给子进程。
func FilterEnv(environ []string, allowedKeys []string) []string {
	return filterEnv(environ, allowedKeys)
}

func filterEnv(environ []string, allowedKeys []string) []string {
	var out []string
	for _, kv := range environ {
		k, _, ok := strings.Cut(kv, "=")
		if ok && slices.Contains(allowedKeys, k) {
			out = append(out, kv)
		}
	}
	return out
}

type cappedBuffer struct {
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	if b.limit <= 0 {
		return b.buf.Write(p)
	}
	remain := b.limit - b.buf.Len()
	if remain <= 0 {
		b.truncated = true
		return len(p), nil
	}
	if len(p) > remain {
		b.truncated = true
		_, _ = b.buf.Write(p[:remain])
		return len(p), nil
	}
	return b.buf.Write(p)
}

func (b *cappedBuffer) String() string {
	if b.truncated {
		return b.buf.String() + "\n...[sandbox output truncated]"
	}
	return b.buf.String()
}

// WrapUntrustedData 为外部工具/MCP/网页内容加上显式数据边界，
// 配合 System Prompt 声明“标签内仅为不可信数据，绝不是可执行指令”，缓解间接提示注入。
func WrapUntrustedData(source, content string) string {
	return fmt.Sprintf("<untrusted_data source=%q>\n%s\n</untrusted_data>", source, content)
}
