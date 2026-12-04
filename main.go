// agentsb は Docker Sandboxes（sbx）上で AI コーディングエージェントを
// 使い捨てサンドボックスとして起動する CLI。
// このファイルにはコマンド定義をまとめてある。複雑なコマンドの実装は
// run.go に、実処理は internal/ 配下にある。
package main

import (
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"

	"agentsb/internal/config"
	"agentsb/internal/envsecret"
	"agentsb/internal/image"
	"agentsb/internal/runlog"
	"agentsb/internal/sandbox"

	"github.com/spf13/cobra"
)

func main() {
	os.Exit(execute())
}

// execute は CLI を実行し、プロセスの終了ステータスを返す。
func execute() int {
	rootCmd.PersistentFlags().BoolVarP(&verboseFlag, "verbose", "v", false, "mirror diagnostic logs to stderr")
	pruneCmd.Flags().BoolVarP(&pruneYes, "yes", "y", false, "skip confirmation prompt")
	stopCmd.Flags().BoolVarP(&stopAll, "all", "a", false, "stop all agentsb sandboxes")
	rmCmd.Flags().BoolVarP(&rmAll, "all", "a", false, "remove all agentsb sandboxes")
	secretCmd.AddCommand(secretClearCmd)
	rootCmd.AddCommand(runCmd, buildCmd, lsCmd, stopCmd, rmCmd, pruneCmd, openCmd, secretCmd)
	rootCmd.PersistentPreRun = func(cmd *cobra.Command, _ []string) {
		runlog.SetVerbose(verboseFlag)
		runlog.Open()
		runlog.Info("command %s", strings.Join(os.Args[1:], " "))
	}
	defer runlog.Close()
	if err := rootCmd.Execute(); err != nil {
		runlog.Warn("command failed: %v", err)
		fmt.Fprintln(os.Stderr, "agentsb:", err)
		return 1
	}
	return exitCode
}

// exitCode は、コマンドが Go のエラーなしに完了したときに伝播させる
// プロセス終了ステータス（例: サンドボックス内エージェントの exit code）。
var exitCode int

// verboseFlag は -v / --verbose。
var verboseFlag bool

// rootCmd は agentsb のルートコマンド。
var rootCmd = &cobra.Command{
	Use:           "agentsb",
	Short:         "Run AI coding agents in Docker Sandboxes",
	SilenceUsage:  true,
	SilenceErrors: true,
}

// runCmd は agentsb run コマンド。エージェント用サンドボックスを起動する。
var runCmd = &cobra.Command{
	Use:               "run",
	ValidArgsFunction: cobra.NoFileCompletions,
	Aliases:           []string{"exec"},
	Short:             "Enter the sandbox for the current directory (builds and creates it as needed)",
	Args:              cobra.NoArgs,
	RunE:              runRun,
}

// buildCmd は agentsb build コマンド。テンプレートを強制リビルドして sbx へ
// ロードし直し、古いテンプレートを prune する。
var buildCmd = &cobra.Command{
	Use:               "build",
	ValidArgsFunction: cobra.NoFileCompletions,
	Short:             "Force rebuild the sandbox template (picks up base image or tool updates)",
	Args:              cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := sandbox.CheckCLI(); err != nil {
			return err
		}
		tag, err := image.EnsureBuilt(true)
		if err != nil {
			return err
		}
		fmt.Printf("built %s\n", tag)
		return nil
	},
}

// lsCmd は agentsb ls コマンド。agentsb 管理サンドボックスを一覧する。
// NAME は完全名から agentsb- を削ったもの、SBX NAME は sbx 上の完全名。
var lsCmd = &cobra.Command{
	Use:               "ls",
	ValidArgsFunction: cobra.NoFileCompletions,
	Aliases:           []string{"list", "ps"},
	Short:             "List agentsb sandboxes (including stopped)",
	Args:              cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := sandbox.CheckCLI(); err != nil {
			return err
		}
		infos, err := sandbox.List()
		if err != nil {
			return err
		}
		table := [][]string{{"NAME", "SBX NAME", "STATUS", "WORKSPACE"}}
		for _, info := range infos {
			if !strings.HasPrefix(info.Name, sandbox.NamePrefix) {
				continue
			}
			short := strings.TrimPrefix(info.Name, sandbox.NamePrefix)
			table = append(table, []string{short, info.Name, info.Status, strings.Join(info.Workspaces, ", ")})
		}
		if len(table) == 1 {
			fmt.Println("no agentsb sandboxes")
			return nil
		}
		printTable(table)
		return nil
	},
}

func printTable(table [][]string) {
	widths := make([]int, len(table[0]))
	for _, row := range table {
		for i, col := range row {
			if n := len(col); n > widths[i] {
				widths[i] = n
			}
		}
	}
	for _, row := range table {
		parts := make([]string, len(row))
		for i, col := range row {
			parts[i] = col + strings.Repeat(" ", widths[i]-len(col))
		}
		fmt.Println(strings.TrimRight(strings.Join(parts, "   "), " "))
	}
}

// targetNames は引数で指定された名前群を返し、省略時はカレントディレクトリの
// サンドボックス名を1件返す。各名前の `agentsb-` プレフィックスは省略できる。
// all が真なら agentsb 管理の全サンドボックス名を返す（名前との併用は不可）。
func targetNames(args []string, all bool) ([]string, error) {
	if all {
		if len(args) > 0 {
			return nil, fmt.Errorf("--all cannot be combined with sandbox names")
		}
		return sandbox.AgentsbNames()
	}
	if len(args) == 0 {
		cwd, err := os.Getwd()
		if err != nil {
			return nil, fmt.Errorf("cannot get working directory: %w", err)
		}
		return []string{sandbox.RunName(cwd)}, nil
	}
	names := make([]string, len(args))
	for i, name := range args {
		if !strings.HasPrefix(name, sandbox.NamePrefix) {
			name = sandbox.NamePrefix + name
		}
		names[i] = name
	}
	return names, nil
}

// completeSandboxNames は stop / rm の引数補完。agentsb 管理のサンドボックス名を
// NamePrefix を除いた形で候補に出し、入力済みの名前は除く（targetNames は
// どちらの形も受け付ける）。ファイル名補完には落とさない。
func completeSandboxNames(_ *cobra.Command, args []string, _ string) ([]string, cobra.ShellCompDirective) {
	names, err := sandbox.AgentsbNames()
	if err != nil {
		return nil, cobra.ShellCompDirectiveError | cobra.ShellCompDirectiveNoFileComp
	}
	given := map[string]bool{}
	for _, a := range args {
		given[strings.TrimPrefix(a, sandbox.NamePrefix)] = true
	}
	var result []string
	for _, n := range names {
		if short := strings.TrimPrefix(n, sandbox.NamePrefix); !given[short] {
			result = append(result, short)
		}
	}
	return result, cobra.ShellCompDirectiveNoFileComp
}

// targetName は targetNames の単一名版。
func targetName(args []string) (string, error) {
	names, err := targetNames(args, false)
	if err != nil {
		return "", err
	}
	return names[0], nil
}

// stopCmd は agentsb stop コマンド。サンドボックスを停止する。
// サンドボックスと home は残るため、次の run で同じ状態から再開できる。
// 複数名を指定すると順に停止する。1件の失敗で残りの停止を止めないため、
// エラーはまとめて末尾で報告する（prune と同じ方針）。
var stopCmd = &cobra.Command{
	Use:               "stop [name...]",
	ValidArgsFunction: completeSandboxNames,
	Short:             "Stop one or more running sandboxes (state is kept; the next run resumes it; defaults to the current directory's)",
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := sandbox.CheckCLI(); err != nil {
			return err
		}
		names, err := targetNames(args, stopAll)
		if err != nil {
			return err
		}
		if len(names) == 0 {
			fmt.Println("no agentsb sandboxes")
			return nil
		}
		var errs []string
		for _, name := range names {
			if err := sandbox.Stop(name); err != nil {
				errs = append(errs, fmt.Sprintf("stop %s: %v", name, err))
				continue
			}
			fmt.Printf("stopped %s\n", name)
		}
		if len(errs) > 0 {
			return fmt.Errorf("stop finished with errors: %s", strings.Join(errs, "; "))
		}
		return nil
	},
}

// stopAll / rmAll は stop / rm の -a/--all。agentsb 管理の全サンドボックスを対象にする。
var stopAll, rmAll bool

// pruneYes は prune の -y/--yes。確認プロンプトをスキップする。
var pruneYes bool

// secretCmd は agentsb secret サブコマンド群。
var secretCmd = &cobra.Command{
	Use:     "secret",
	Aliases: []string{"secrets"},
	Short:   "Manage sbx proxy-injected secrets",
}

// secretClearCmd は sbx に登録済みのシークレットをすべて削除する。
var secretClearCmd = &cobra.Command{
	Use:               "clear",
	ValidArgsFunction: cobra.NoFileCompletions,
	Short:             "Remove all sbx secrets (global and sandbox-scoped)",
	Args:              cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := sandbox.CheckCLI(); err != nil {
			return err
		}
		return envsecret.Clear()
	},
}

// pruneCmd は agentsb prune コマンド。agentsb が管理する全サンドボックス・
// 全テンプレート・認証情報・ビルド作業ディレクトリを削除するフルリセット。
// 認証情報が消えるため次回 run では各サンドボックスで再ログインが必要になる。
var pruneCmd = &cobra.Command{
	Use:               "prune",
	ValidArgsFunction: cobra.NoFileCompletions,
	Short:             "Remove all agentsb sandboxes, templates, and stored credentials (full reset)",
	Args:              cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		if !pruneYes && !confirmPrune() {
			fmt.Println("aborted")
			return nil
		}
		if err := sandbox.CheckCLI(); err != nil {
			return err
		}

		var errs []string
		names, err := sandbox.AgentsbNames()
		if err != nil {
			errs = append(errs, err.Error())
		}
		for _, name := range names {
			if err := sandbox.Remove(name); err != nil {
				errs = append(errs, fmt.Sprintf("remove %s: %v", name, err))
			}
		}
		if err := image.DeleteAll(); err != nil {
			errs = append(errs, err.Error())
		}
		if err := envsecret.Clear(); err != nil {
			errs = append(errs, err.Error())
		}
		root, err := config.Root()
		if err != nil {
			return err
		}
		if err := os.RemoveAll(root); err != nil {
			errs = append(errs, err.Error())
		}
		if len(errs) > 0 {
			return fmt.Errorf("prune finished with errors: %s", strings.Join(errs, "; "))
		}
		fmt.Println("pruned all agentsb sandboxes, templates, and credentials")
		return nil
	},
}

// confirmPrune は破壊的な操作であることを明示し、標準入力で確認を取る。
func confirmPrune() bool {
	fmt.Print("This removes all agentsb sandboxes, templates, and stored credentials. Continue? [y/N] ")
	var reply string
	fmt.Scanln(&reply)
	return strings.ToLower(strings.TrimSpace(reply)) == "y"
}

// openCmd は agentsb open コマンド。カレントディレクトリのサンドボックスの
// ポートをホストへ公開し、サンドボックス内で動くサーバーをブラウザで開く。
// microVM のためサンドボックスの IP へ直接は届かず、`sbx ports --publish` で
// 明示的に公開して localhost 経由でアクセスする。
var openCmd = &cobra.Command{
	Use:               "open [port]",
	ValidArgsFunction: cobra.NoFileCompletions,
	Short:             "Publish the sandbox's port and open it in the browser (defaults to port 8000)",
	Args:              cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := sandbox.CheckCLI(); err != nil {
			return err
		}
		port := 8000
		if len(args) == 1 {
			p, err := strconv.Atoi(args[0])
			if err != nil || p < 1 || p > 65535 {
				return fmt.Errorf("invalid port %q", args[0])
			}
			port = p
		}
		name, err := targetName(nil)
		if err != nil {
			return err
		}
		exists, err := sandbox.Has(name)
		if err != nil {
			return err
		}
		if !exists {
			return fmt.Errorf("no sandbox for this directory — start one with `agentsb run`")
		}
		// 公開済みのポートを再度 publish するとエラーになる可能性があるため、
		// 失敗は警告に留めてブラウザは開く（初回公開なら成功する）。
		if err := sandbox.PublishPort(name, port); err != nil {
			runlog.Warn("publish port %d failed (may already be published): %v", port, err)
			fmt.Fprintf(os.Stderr, "agentsb: warning: publish port %d: %v\n", port, err)
		}
		url := fmt.Sprintf("http://localhost:%d/", port)
		fmt.Println(url)
		// ブラウザ起動は macOS の open のみ。他 OS は URL 表示だけでよい。
		if runtime.GOOS == "darwin" {
			if err := exec.Command("open", url).Run(); err != nil {
				return fmt.Errorf("open %s: %w", url, err)
			}
		}
		return nil
	},
}

// rmCmd は agentsb rm コマンド。サンドボックスを削除する（稼働中でも
// `sbx rm --force` で停止込みで消える）。認証情報は `~/.agentsb/home` に
// 別途永続化されており、他のサンドボックスとも共有しているため、ここでは
// 削除しない。名前を省略するとカレントディレクトリのサンドボックスを対象に
// する。複数名を指定すると順に削除する。1件の失敗で残りの削除を止めないため、
// エラーはまとめて末尾で報告する（prune と同じ方針）。
var rmCmd = &cobra.Command{
	Use:               "rm [name...]",
	ValidArgsFunction: completeSandboxNames,
	Aliases:           []string{"delete", "remove"},
	Short:             "Remove one or more sandboxes (defaults to the current directory's)",
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := sandbox.CheckCLI(); err != nil {
			return err
		}
		names, err := targetNames(args, rmAll)
		if err != nil {
			return err
		}
		if len(names) == 0 {
			fmt.Println("no agentsb sandboxes")
			return nil
		}
		var errs []string
		for _, name := range names {
			exists, err := sandbox.Has(name)
			if err != nil {
				errs = append(errs, err.Error())
				continue
			}
			if !exists {
				errs = append(errs, fmt.Sprintf("no sandbox named %s", name))
				continue
			}
			if err := sandbox.Remove(name); err != nil {
				errs = append(errs, fmt.Sprintf("remove %s: %v", name, err))
				continue
			}
			fmt.Printf("removed %s\n", name)
		}
		if len(errs) > 0 {
			return fmt.Errorf("rm finished with errors: %s", strings.Join(errs, "; "))
		}
		return nil
	},
}
