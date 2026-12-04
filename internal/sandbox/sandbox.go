// Package sandbox は Docker Sandboxes の `sbx` CLI をラップする。
// サンドボックスの作成・exec・停止・削除・ファイルコピーと、
// テンプレート（サンドボックス用イメージ）のロード・削除を担当する。
package sandbox

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"agentsb/internal/runlog"
)

//go:embed kits/ssh-agent/ssh-agent.yaml
var sshAgentKitYAML []byte

const (
	// HomeDir はサンドボックス側の agent ユーザーの home ディレクトリ。
	// docker/sandbox-templates 系イメージは root と agent の 2 ユーザーを持つ。
	HomeDir = "/home/agent"

	// NamePrefix は agentsb が管理するサンドボックス名のプレフィックス。
	NamePrefix = "agentsb-"
)

// cliTimeout は即応するはずの `sbx` サブコマンド1回あたりの上限。
// sbx が無応答になっても agentsb 側が無限に固まらないようにするための保険。
const cliTimeout = 30 * time.Second

// slowTimeout はサンドボックスの作成やテンプレートのロードなど、
// microVM の準備や大きなデータ転送を伴う操作の上限。
const slowTimeout = 10 * time.Minute

// CheckCLI は `sbx` CLI が使えることを確認する。
// 常駐サービスの起動管理は不要で、PATH の確認だけでよい。
func CheckCLI() error {
	if _, err := exec.LookPath("sbx"); err != nil {
		return fmt.Errorf(
			"the `sbx` CLI is not available — install Docker Sandboxes: " +
				"`brew install docker/tap/sbx` (https://docs.docker.com/ai/sandboxes/)",
		)
	}
	return nil
}

// runCLI は `sbx` サブコマンドを実行し、失敗時は stderr をエラーに含める。
// 成功時の stdout を返す。呼び出し内容は runlog に残す。
func runCLI(timeout time.Duration, args ...string) ([]byte, error) {
	runlog.Info("sbx %s", strings.Join(args, " "))
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sbx", args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			runlog.Warn("sbx %s timed out after %s", strings.Join(args, " "), timeout)
			return out, fmt.Errorf("sbx %s: timed out after %s", strings.Join(args, " "), timeout)
		}
		detail := strings.TrimSpace(stderr.String())
		if detail == "" {
			detail = strings.TrimSpace(string(out))
		}
		if detail != "" {
			runlog.Warn("sbx %s failed: %v: %s", strings.Join(args, " "), err, detail)
			return out, fmt.Errorf("%w: %s", err, detail)
		}
		runlog.Warn("sbx %s failed: %v", strings.Join(args, " "), err)
		return out, err
	}
	return out, nil
}

// Create はサンドボックスを作成する。ワークスペース（ホストのディレクトリ）は
// sbx がサンドボックス内の同じパスへマウントする。エージェント引数はテンプレート
// の拡張元バリアントと一致させる必要があり、agentsb のテンプレートは
// docker/sandbox-templates:shell を拡張するため `shell` 固定。
// リソースは指定せず sbx のデフォルト（CPU: ホストの全 CPU、メモリ: ホストの
// 50%・上限 32 GiB）に任せる。
// forwardSSH が true のとき、v3 の shell kit は ssh-agent を要求しないため
// mixin を足す。要求が無いサンドボックスには SSH_AUTH_SOCK が渡らない。
func Create(name, template, workspace string, forwardSSH bool) error {
	args := []string{"create", "--name", name, "--template", template}
	var kitDir string
	if forwardSSH {
		var err error
		kitDir, err = writeSSHAgentKit()
		if err != nil {
			return err
		}
		defer os.RemoveAll(kitDir)
		args = append(args, "--kit", kitDir)
		runlog.Info("sbx create will request ssh-agent@1 via %s", kitDir)
	}
	args = append(args, "shell", workspace)
	if _, err := runCLI(slowTimeout, args...); err != nil {
		return fmt.Errorf("sbx create: %w", err)
	}
	runlog.Info("created sandbox %s template=%s workspace=%s forwardSSH=%v", name, template, workspace, forwardSSH)
	StopShellAptRefresh(name)
	return nil
}

func writeSSHAgentKit() (string, error) {
	dir, err := os.MkdirTemp("", "agentsb-ssh-agent-kit-*")
	if err != nil {
		return "", fmt.Errorf("cannot create ssh-agent kit dir: %w", err)
	}
	path := filepath.Join(dir, "ssh-agent.yaml")
	if err := os.WriteFile(path, sshAgentKitYAML, 0o644); err != nil {
		os.RemoveAll(dir)
		return "", fmt.Errorf("cannot write ssh-agent kit: %w", err)
	}
	return dir, nil
}

// StopShellAptRefresh は sbx の shell エージェントが起動時にバックグラウンドで
// 走らせる `apt-get update -qq` を止める。プロキシ経由で Ubuntu ミラーへの
// 接続がハングすると apt ロックを握り続け、ユーザーの apt を阻害するため。
// マッチは shell 起動コマンド固有の `-qq` に限定し、手動の apt update は対象外。
// プロセスが無い場合の pkill 失敗は無視する。
func StopShellAptRefresh(name string) {
	if _, err := runCLI(cliTimeout, "exec", name, "sudo", "pkill", "-f", "apt-get update -qq"); err != nil {
		runlog.Info("shell apt-get refresh not running (or already finished): %v", err)
		return
	}
	runlog.Info("stopped shell agent apt-get refresh in %s", name)
}

// ExecArgs は起動済みサンドボックスでセッションを開始する `sbx exec` の引数列を
// 返す。実行ユーザーはイメージの USER（agent）がそのまま使われ、作業ディレクトリ
// は -w で指定する（sbx はワークスペースをホストと同じパスにマウントする）。
// env は `KEY=VALUE` 形式（set-custom のプレースホルダなど）。`-e` で渡す。
func ExecArgs(name, workdir string, tty bool, env []string, command []string) []string {
	args := []string{"exec", "-i"}
	if tty {
		args = append(args, "-t")
	}
	for _, e := range env {
		if e == "" {
			continue
		}
		args = append(args, "-e", e)
	}
	args = append(args, "-w", workdir, name)
	return append(args, command...)
}

// RunName はカレントディレクトリのパスから決定的なサンドボックス名を生成する。
// 同じディレクトリでは常に同じ名前になるため、同時に起動できる run は
// ディレクトリごとに 1 つ。
func RunName(cwd string) string {
	return NamePrefix + pathKey(cwd)
}

// pathKey はディレクトリ名をサンドボックス名に使える文字（英小文字・数字・
// ハイフン）に正規化する。
func pathKey(path string) string {
	base := filepath.Base(path)
	var b strings.Builder
	for _, r := range strings.ToLower(base) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteRune('-')
		}
	}
	return strings.Trim(b.String(), "-")
}

// Names は全サンドボックスの名前一覧を返す（`sbx ls -q`、停止中も含む）。
func Names() ([]string, error) {
	out, err := runCLI(cliTimeout, "ls", "-q")
	if err != nil {
		return nil, fmt.Errorf("sbx ls: %w", err)
	}
	var names []string
	for _, line := range strings.Split(string(out), "\n") {
		if name := strings.TrimSpace(line); name != "" {
			names = append(names, name)
		}
	}
	runlog.Info("sbx ls: %d entries", len(names))
	return names, nil
}

// AgentsbNames は agentsb が管理するサンドボックス名の一覧を返す。
func AgentsbNames() ([]string, error) {
	all, err := Names()
	if err != nil {
		return nil, err
	}
	var result []string
	for _, name := range all {
		if strings.HasPrefix(name, NamePrefix) {
			result = append(result, name)
		}
	}
	return result, nil
}

// Has は指定した名前のサンドボックスが存在するかを返す（停止中も含む）。
func Has(name string) (bool, error) {
	names, err := Names()
	if err != nil {
		return false, err
	}
	for _, n := range names {
		if n == name {
			return true, nil
		}
	}
	return false, nil
}

// Info は `sbx ls --json` の1件分のうち agentsb が使う項目。
type Info struct {
	Name       string   `json:"name"`
	Status     string   `json:"status"`
	Workspaces []string `json:"workspaces"`
}

// List は停止中を含む全サンドボックスを `sbx ls --json` から返す。
func List() ([]Info, error) {
	out, err := runCLI(cliTimeout, "ls", "--json")
	if err != nil {
		return nil, fmt.Errorf("sbx ls: %w", err)
	}
	return parseList(out)
}

func parseList(data []byte) ([]Info, error) {
	var infos []Info
	if err := json.Unmarshal(data, &infos); err != nil {
		return nil, fmt.Errorf("parse sbx ls --json: %w", err)
	}
	return infos, nil
}

// Stop は指定した名前のサンドボックスを停止する。
func Stop(name string) error {
	_, err := runCLI(cliTimeout, "stop", name)
	return err
}

// Remove はサンドボックスを削除する。稼働中でも --force で停止込みで消せる。
func Remove(name string) error {
	if _, err := runCLI(slowTimeout, "rm", "--force", name); err != nil {
		return fmt.Errorf("sbx rm: %w", err)
	}
	return nil
}

// PublishPort はサンドボックス内のポートをホストの同じ番号へ公開する。
// microVM のためサンドボックスの IP へ直接は届かず、`agentsb open` は
// これで公開してから localhost へアクセスする。
func PublishPort(name string, port int) error {
	p := strconv.Itoa(port)
	_, err := runCLI(cliTimeout, "ports", name, "--publish", p+":"+p)
	return err
}

// AllowNetwork はサンドボックスに対し、指定ホストへの外向き通信を許可する。
// sbx secret set-custom の対象ドメインは allow されていないと注入に失敗するため、
// カスタムシークレット登録前に呼ぶ。
func AllowNetwork(name string, hosts []string) error {
	if len(hosts) == 0 {
		return nil
	}
	_, err := runCLI(cliTimeout, "policy", "allow", "network", "--sandbox", name, strings.Join(hosts, ","))
	return err
}

// CopyToSandbox はホストのファイルをサンドボックス内へコピーする（`sbx cp`）。
func CopyToSandbox(name, hostPath, sandboxPath string) error {
	_, err := runCLI(cliTimeout, "cp", hostPath, name+":"+sandboxPath)
	return err
}

// CopyFromSandbox はサンドボックス内のファイルをホストへコピーする（`sbx cp`）。
func CopyFromSandbox(name, sandboxPath, hostPath string) error {
	_, err := runCLI(cliTimeout, "cp", name+":"+sandboxPath, hostPath)
	return err
}

// ChownAgent はサンドボックス内の path の所有者を agent に変更する。
// `sbx cp` の書き込みユーザーに依存しないよう、コピー後に呼ぶ。
// `exec` はイメージの既定ユーザー（agent）で動くため sudo を経由する
// （docker/sandbox-templates 系イメージは agent にパスワードなし sudo を付与済み）。
func ChownAgent(name, path string) error {
	_, err := runCLI(cliTimeout, "exec", name, "sudo", "chown", "agent:agent", path)
	return err
}

// PathExists はサンドボックス内に指定パスが存在するかを返す。
// cp のエラーメッセージに頼らず `exec ... test -e` で明示的に確認する。
func PathExists(name, path string) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), cliTimeout)
	defer cancel()
	err := exec.CommandContext(ctx, "sbx", "exec", name, "test", "-e", path).Run()
	if err == nil {
		return true, nil
	}
	if ctx.Err() == context.DeadlineExceeded {
		return false, fmt.Errorf("sbx exec test -e %s: timed out after %s", path, cliTimeout)
	}
	if _, ok := err.(*exec.ExitError); ok {
		return false, nil
	}
	return false, fmt.Errorf("sbx exec test -e %s: %w", path, err)
}

// LoadTemplate は `docker image save` で書き出した tar をサンドボックス
// ランタイムへロードする。sbx はホストの Docker のイメージストアを共有しない
// ため、ローカルビルドしたテンプレートはレジストリへ push する代わりに
// これでロードする。
func LoadTemplate(tarPath string) error {
	if _, err := runCLI(slowTimeout, "template", "load", tarPath); err != nil {
		return fmt.Errorf("sbx template load: %w", err)
	}
	return nil
}

// TemplateExists は指定タグのテンプレートがロード済みかを返す。
// 判定できない場合は false を返し、呼び出し側の再ビルド（冪等）に倒す。
func TemplateExists(tag string) bool {
	out, err := runCLI(cliTimeout, "template", "ls")
	if err != nil {
		runlog.Warn("sbx template ls failed, assuming %s is absent: %v", tag, err)
		return false
	}
	for _, line := range strings.Split(string(out), "\n") {
		for _, ref := range templateRefs(line) {
			if ref == tag {
				runlog.Info("template %s exists", tag)
				return true
			}
		}
	}
	runlog.Info("template %s not loaded", tag)
	return false
}

// ListTemplates は basePrefix に一致するロード済みテンプレートのタグ一覧を返す。
func ListTemplates(basePrefix string) ([]string, error) {
	out, err := runCLI(cliTimeout, "template", "ls")
	if err != nil {
		return nil, err
	}
	var result []string
	for _, line := range strings.Split(string(out), "\n") {
		for _, ref := range templateRefs(line) {
			if strings.HasPrefix(ref, basePrefix+":") {
				result = append(result, ref)
			}
		}
	}
	return result, nil
}

// RemoveTemplate はロード済みテンプレートを削除する。
func RemoveTemplate(tag string) error {
	_, err := runCLI(cliTimeout, "template", "rm", tag)
	return err
}

// templateRefs は template ls の1行から name:tag 形式の参照を取り出す。
// 出力形式が「repository:tag ...」のように結合されている場合と、
// 「REPOSITORY TAG ...」のように列が分かれている場合の両方を許容する。
func templateRefs(line string) []string {
	fields := strings.Fields(line)
	var refs []string
	for i, f := range fields {
		if strings.Contains(f, ":") {
			refs = append(refs, f)
		} else if i+1 < len(fields) {
			refs = append(refs, f+":"+fields[i+1])
		}
	}
	return refs
}
