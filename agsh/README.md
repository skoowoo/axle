# agsh

**agsh** 是一个面向 AI Agent 的 Go POSIX / Bash 执行引擎与独立 CLI。它在纯 Go 解释器 `mvdan.cc/sh/v3/interp` 之上，构建了 **Command · Path · Env 三大防护能力**、**OS 级无容器沙箱**、**结构化审计**以及**面向 Agent 的运行时控制**。

作为 `axle` 仓库下的独立 Go 子模块（`github.com/skoowoo/axle/agsh`），仅依赖 `mvdan.cc/sh/v3` 与 `golang.org/x/sys`（Go 1.26+），外部项目可单独 `go get` 引入。

---

## 核心功能

### 三大防护能力：Command · Path · Env

- **Command（命令管控）**：在变量、命令替换与 glob **展开之后**逐条校验（防 `CMD=rm; $CMD -rf /` 绕过）；内置可扩展命令分类器（`readonly` / `mutating` / `destructive` / `network` / `exec_wrapper`）、`Allow / Ask / Deny` 规则与并发安全热更新（支持审批后动态缓存当前会话放行），同一套规则还支持 `Explain` 静态 AST 预分析。
- **Path（路径守卫）**：工作区根边界、符号链接逃逸防护与读写彻底分离的 `Allow / Ask / Deny` 规则（支持目录前缀、`~/`、glob 如 `.env*` 及自定义函数），动态热更新并自动同步至 OS 沙箱。
- **Env（环境变量管控）**：子进程环境变量白/黑名单（支持 `*`/`?` glob）、内置敏感凭证脱敏（`*_TOKEN`、`*_API_KEY`、`*_SECRET`、`SSH_AUTH_SOCK` 等）、显式变量注入及可选非交互防挂死默认变量，不依赖 OS 沙箱即可生效。

### OS 级沙箱、审计与 Agent 运行时

- **Sandbox（无容器 OS 沙箱）**：原生集成 macOS Seatbelt 与 Linux Landlock（ABI v4 支持 TCP 网络限制），自动继承 `Path` 的读写白/黑名单，支持网络隔离（`all` / `localhost` / `none`），无需 Docker 或守护进程。
- **Audit（结构化审计）**：内置 JSONL 审计流（`0600` 权限追加写入）与回调 Sink，完整记录 `run_start`、`run_end`、`exec`、`file_open`、`file_stat`、`dir_change`、`approval` 事件。
- **Agent 运行时能力**：单 `Shell` 实例跨多次 `Run` 保留 `cwd`、变量与函数；支持超时与进程组清理、实时流式输出镜像、防 OOM 的 `MaxBytes` / `MaxLines` 截断与懒落盘 artifact + ANSI/`\r` 清洗，以及纯 Go 进程内内置命令扩展（跳过 fork/exec）。

---

## 安装

```sh
# 作为 Go SDK 引入
go get github.com/skoowoo/axle/agsh

# 直接安装 CLI
go install github.com/skoowoo/axle/agsh/cmd/agsh@latest

# 或在仓库内源码构建
cd agsh && go build -o agsh ./cmd/agsh
```

---

## 配置文件（CLI 与 Go SDK 共享）

CLI 在未传 `--config` 且 `~/.config/agsh/config.json` 存在时自动加载（传 `--config <file>` 指定其他路径，传 `--config -` 禁用；Go SDK 可通过 `agsh.LoadConfigFile` 主动加载）。

可以直接拷贝仓库模板 [config.example.json](./config.example.json) 到 Home 目录使用：

```sh
mkdir -p ~/.config/agsh
cp agsh/config.example.json ~/.config/agsh/config.json
```

也可以直接复制以下完整默认配置保存为 `~/.config/agsh/config.json`（所有字段均可选，未知字段会严格报错）：

```json
{
  "mode": "safe",
  "timeout": "2m",
  "command": {
    "allow": [
      "go test",
      "go build",
      "go vet"
    ],
    "deny": [
      "rm -rf /",
      "git push --force"
    ],
    "ask": [
      "git push",
      "npm publish"
    ],
    "deny_categories": [
      "destructive"
    ],
    "classify": {}
  },
  "path": {
    "root": ".",
    "restrict_reads": false,
    "allow_read": [],
    "allow_write": [],
    "deny_read": [],
    "deny_write": [
      ".git/hooks",
      ".git/config"
    ],
    "ask_read": [],
    "ask_write": [],
    "deny_sensitive_paths": true
  },
  "env": {
    "non_interactive": true,
    "deny_sensitive": true,
    "allow": [],
    "deny": [],
    "set": {}
  },
  "sandbox": {
    "backend": "auto",
    "network": "all",
    "deny_temp_write": false
  },
  "output": {
    "max_bytes": 32768,
    "max_lines": 500,
    "artifact_dir": "",
    "max_spill_bytes": 10485760,
    "sanitize": true,
    "disable_marker": false
  },
  "audit_log": ""
}
```

---

## CLI 使用

```sh
# 探测当前主机可用的 OS 沙箱能力
agsh doctor
agsh doctor --json

# 执行命令（默认 safe 模式 + auto 沙箱）
agsh -c "git status && go list ./..."
agsh --mode readonly -c "git log --oneline -5"

# 从脚本文件或 stdin 执行
agsh ./script.sh
echo 'echo hello' | agsh

# 二进制集成：指定配置文件并输出结构化 JSON 结果
agsh --config agsh.json --json -c "git status && go test ./..."

# 静态 AST 预分析（不执行，输出每条命令与重定向的裁决）
agsh explain --mode readonly "git status && rm -rf tmp"
agsh explain --config agsh.json --json "git status && rm -rf tmp"
```

### 子命令、参数与退出码

| 命令 | 说明 |
| --- | --- |
| `agsh [flags] -c "<script>"` | 执行命令字符串（POSIX `sh -c` 兼容） |
| `agsh [flags] <script-file>` | 执行脚本文件 |
| `agsh [flags]`（无参数） | 从 stdin 读取脚本执行 |
| `agsh explain [flags] "<script>"` | 静态 AST 预分析；`--json` 输出 `Explanation` |
| `agsh doctor [--json]` | 探测主机 OS 沙箱能力 |
| `agsh version` / `--version` / `-V` | 打印版本号 |

仅 5 个命令行参数（`explain` 复用同一组参数；CLI 显式传入的 `--mode` / `--cwd` 覆盖配置文件）：

| 参数 | 默认值 | 说明 |
| --- | --- | --- |
| `-c "<script>"` | — | 执行命令字符串 |
| `--config <file\|->` | `~/.config/agsh/config.json`（存在时自动加载） | JSON 配置文件；传 `-` 跳过默认配置 |
| `--mode <readonly\|safe\|allowlist\|bypass>` | `safe` | 策略模式（覆盖配置文件） |
| `--cwd <dir>` | 当前目录 | 工作目录（同时作为默认工作区根边界） |
| `--json` | `false` | 输出结构化 JSON 结果 |

退出码：`0` 成功 ｜ 外部命令退出码透传 ｜ `2` 参数、配置或语法错误 ｜ `124` 超时 ｜ `126` 策略拒绝 ｜ `127` 命令未找到或脚本不可读。

---

## Go SDK 集成

根包 `github.com/skoowoo/axle/agsh` 导出了所有高频类型（纯 Go 类型别名，与子包完全互通），**单行 `import` 即可接入**。

### 1. 极简接入

```go
package main

import (
	"context"
	"fmt"
	"log"
	"os"

	"github.com/skoowoo/axle/agsh"
)

func main() {
	// Linux Landlock 通过自执行 trampoline 安装规则，启用 Landlock 时需放在 main() 首行（非 Linux 为空实现）
	agsh.MaybeRunTrampoline()

	ws, _ := os.Getwd()
	sh, err := agsh.New(agsh.Config{
		Dir:     ws,
		Sandbox: agsh.SandboxConfig{Backend: agsh.AutoSandbox()},
	})
	if err != nil {
		log.Fatal(err)
	}
	defer sh.Close()

	res := sh.Run(context.Background(), "git status && ls -la")
	fmt.Printf("exit=%d denied=%v\n%s", res.ExitCode, res.Denied, res.Stdout.Text)

	// 同一 Shell 多次 Run 保留 cwd、变量与函数状态
	res2 := sh.Run(context.Background(), "echo $PWD")
	fmt.Print(res2.Stdout.Text)
}
```

> **Linux 提示**：若宿主不希望复用自身二进制作为 trampoline，可构造 `sandbox.Landlock{TrampolinePath: "/path/to/agsh"}` 指定独立的 `agsh` 可执行文件。

### 2. 从配置文件加载并扩展

Go 宿主可以直接复用与 CLI 相同的 JSON 配置文件，加载后再叠加审批回调、内置命令或动态规则：

```go
fc, err := agsh.LoadConfigFile("agsh.json")
if err != nil {
	log.Fatal(err)
}
cfg, eng, err := fc.BuildConfig(ws, "")
if err != nil {
	log.Fatal(err)
}
cfg.Approver = myApprover
eng.Allow("make test") // 并发安全热更新

sh, err := agsh.New(cfg)
```

### 3. 纯代码完整集成（三大防护 + 审批 + 沙箱 + 审计 + 输出预算）

```go
package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/skoowoo/axle/agsh"
)

func main() {
	agsh.MaybeRunTrampoline()
	ws, _ := os.Getwd()

	// 1. 扩展命令分类器（可选）
	cls := agsh.DefaultClassifier().Clone()
	cls.Set("mycli", agsh.CategoryReadOnly)
	cls.SetFunc("myctl", func(args []string) (agsh.CommandCategory, string, bool) {
		if len(args) > 0 && args[0] == "get" {
			return agsh.CategoryReadOnly, "myctl get", true
		}
		return agsh.CategoryMutating, "myctl", true
	})

	// 2. 统一配置 Command 与 Path 防护（均支持运行时热更新，Path 规则自动透传至 OS 沙箱）
	eng := agsh.NewEngine(agsh.PolicyConfig{
		Mode:       agsh.ModeSafe,
		Classifier: cls,
		PathGuard:  agsh.NewPathGuard(agsh.PathGuardConfig{Root: ws}),
	}).
		// Command 白 / 黑 / 审批名单 & 分类规则 & 自定义函数
		Allow("go test", "go build").
		Deny("rm -rf *", "git push --force").
		Ask("npm publish").
		AddRule(agsh.Rule{
			Name:     "no-destructive",
			Action:   agsh.Deny,
			Category: agsh.CategoryDestructive,
			Reason:   "禁止破坏性命令",
		}).
		AddRule(agsh.Rule{
			Name:   "curl-get-only",
			Action: agsh.Allow,
			Prefix: "curl",
			Match: func(req agsh.CommandRequest) bool {
				return !slices.Contains(req.Argv[1:], "-X")
			},
		}).
		// Path 读写分离白 / 黑 / 审批名单
		AllowRead("/shared/docs").
		AllowWrite(filepath.Join(os.Getenv("HOME"), ".cache/go-build")).
		DenyRead(agsh.DefaultSensitivePaths()...).
		DenyWrite(".git/hooks", ".git/config").
		AskWrite(".env*")

	// 3. 审批回调：批准后可调用 eng.Allow(...) 动态写入当前会话白名单
	approver := agsh.ApproverFunc(func(ctx context.Context, req agsh.ApprovalRequest) (bool, error) {
		ok, remember := askUser(ctx, req) // 宿主自己的确认交互
		if ok && remember && req.Decision.Scope != "" {
			eng.Allow(req.Decision.Scope)
		}
		return ok, nil
	})

	sb, err := agsh.ResolveSandbox("auto") // 或 "strict" / "seatbelt" / "landlock" / "off"
	if err != nil {
		log.Fatal(err)
	}
	auditSink, err := agsh.OpenAuditFile(filepath.Join(ws, ".agsh/audit.jsonl"))
	if err != nil {
		log.Fatal(err)
	}

	// 4. 组装 Shell：Env 防护 + OS 沙箱 + 审计 + 输出预算 + 实时流式镜像
	sh, err := agsh.New(agsh.Config{
		SessionID: "sess-1",
		Dir:       ws,
		Policy:    eng,
		Approver:  approver,
		Env: agsh.EnvConfig{
			NonInteractive: true,
			DenySensitive:  true,
			Allow:          []string{"GOFLAGS"},
			Deny:           []string{"CORP_*"},
		},
		Sandbox: agsh.SandboxConfig{
			Backend: sb,
			Network: agsh.NetworkLocalhost,
		},
		Audit: auditSink,
		Output: agsh.OutputConfig{
			MaxBytes:    32 * 1024,
			MaxLines:    500,
			ArtifactDir: filepath.Join(ws, ".agsh/artifacts"),
			Sanitize:    true,
		},
		Timeout:      2 * time.Minute,
		StreamStdout: os.Stdout,
	})
	if err != nil {
		log.Fatal(err)
	}
	defer sh.Close()

	// 静态预分析（不执行）
	exp := sh.Explain("git status && rm -rf tmp")
	fmt.Print(agsh.FormatExplanation(exp))

	// 执行命令
	res := sh.Run(context.Background(), "go test ./...")
	if res.Stdout.Truncated && res.Stdout.ArtifactPath != "" {
		fmt.Printf("完整输出已落盘：%s（省略 %d 字节）\n", res.Stdout.ArtifactPath, res.Stdout.OmittedBytes)
	}
}
```

### 4. 策略模式、内置命令与 API 速查

| 模式 | 只读命令 | 变更/未分类命令 | 文件写 | 典型场景 |
| --- | --- | --- | --- | --- |
| `ModeReadOnly` | 允许 | 拒绝 | 拒绝 | 只读探测、代码理解 |
| `ModeSafe` | 允许 | `Ask` | `Ask` | 交互式 Agent（默认） |
| `ModeAllowlist` | 拒绝 | 拒绝 | 拒绝 | 仅允许显式 `Allow` 规则 |
| `ModeBypass` | 允许 | 允许 | 允许 | 受信任自动化（仍受显式 `Deny` 与 `PathGuard` 兜底） |

规则优先级（Command 与 Path 一致）：**显式 `Deny` > 显式 `Ask` > 显式 `Allow` > 基线模式**。

- **纯 Go 内置命令（跳过 fork/exec）**：注册后拦截裸命令名直接进程内执行（仍先经过策略判定；显式路径如 `/bin/ls` 仍走外部进程）：
  ```go
  reg := agsh.NewBuiltinRegistry()
  reg.Register("hello", func(ctx context.Context, io agsh.BuiltinIO, args []string) (uint8, error) {
  	fmt.Fprintln(io.Stdout, "from builtin")
  	return 0, nil
  })
  // 传入 agsh.Config{Builtins: reg}
  ```
- **动态热更新方法（`DefaultEngine`，COW 无锁读）**：
  - Command：`Allow` / `Deny` / `Ask` / `AddRule` / `RemoveRule` / `SetMode`
  - Path：`AllowRead` / `AllowWrite` / `DenyRead` / `DenyWrite` / `DenyPath` / `AskRead` / `AskWrite` / `AddPathRule` / `RemovePathRule`
- **`agsh.Config`**：`SessionID`、`Dir`、`Stdin`、`Policy`、`Approver`、`Env`（`Base` / `Set` / `NonInteractive` / `DenySensitive` / `Allow` / `Deny`）、`Sandbox`（`Backend` / `Network` / `DenyTempWrite`）、`Builtins`、`Audit`、`Output`（`MaxBytes` / `MaxLines` / `ArtifactDir` / `MaxSpillBytes` / `Sanitize` / `DisableMarker`）、`Timeout`、`StreamStdout`、`StreamStderr`。
- **`Shell` 方法**：`Run(ctx, script) Result`、`Explain(script) Explanation`、`Dir() string`、`Reset()`、`Close() error`。
- **`agsh.Result`**：`RunID`、`ExitCode`、`Cwd`、`DurationMs`、`TimedOut`、`Denied`、`DenyReason`、`Stdout` / `Stderr`（`Snapshot` 含 `Text`、`TotalBytes`、`TotalLines`、`Truncated`、`OmittedBytes`、`OmittedLines`、`ArtifactPath`、`SpillTruncated`）、`Err`。
