package image

import (
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"agentsb/internal/config"
)

func writeFile(t *testing.T, path, contents string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(contents), 0644); err != nil {
		t.Fatal(err)
	}
}

func TestBuildContextContainsOnlyContainerfile(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	path, err := writeBuildContext()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(filepath.Dir(path)) })
	data, err := os.ReadFile(path)
	if err != nil || string(data) != containerfile {
		t.Fatalf("base definition changed: %v", err)
	}
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil || len(entries) != 1 || entries[0].Name() != "Containerfile" {
		t.Fatalf("unexpected build context: %v, %v", entries, err)
	}
}

// ビルド結果が同じなら sbx への再ロードを省き、変われば別タグをロードする。
func TestEnsureBuiltUsesDockerResultForTemplate(t *testing.T) {
	for _, cached := range []bool{true, false} {
		t.Run(fmt.Sprint(cached), func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			dir := t.TempDir()
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			imageID := "sha256:" + strings.Repeat("a", 64)
			content := "layers and config\n"
			sum := sha256.Sum256([]byte(content))
			tag := fmt.Sprintf("%s:%x", imageBase, sum[:6])
			t.Setenv("TEST_IMAGE_CONTENT", strings.TrimSpace(content))
			t.Setenv("TEST_IMAGE_ID", imageID)
			t.Setenv("TEST_TEMPLATE_TAG", tag)
			t.Setenv("TEST_TEMPLATE_CACHED", fmt.Sprint(cached))
			recorded := filepath.Join(dir, "calls")
			t.Setenv("TEST_CALLS", recorded)
			scripts := map[string]string{
				"git": "#!/bin/sh\nexit 1\n",
				"docker": `#!/bin/sh
printf 'docker %s\n' "$*" >> "$TEST_CALLS"
case "$1 $2" in
  'image inspect') [ "$5" = "$TEST_IMAGE_ID" ] && printf '%s\n' "$TEST_IMAGE_CONTENT" ;;
  'image tag') [ "$3" = "$TEST_IMAGE_ID" ] && [ "$4" = "$TEST_TEMPLATE_TAG" ] ;;
  'image save') touch "$5" ;;
  *)
    [ "$1" = build ] || exit 1
    while [ "$#" -gt 0 ]; do
      if [ "$1" = --iidfile ]; then printf '%s\n' "$TEST_IMAGE_ID" > "$2"; exit; fi
      shift
    done
    exit 1 ;;
esac
`,
				"sbx": `#!/bin/sh
printf 'sbx %s\n' "$*" >> "$TEST_CALLS"
case "$1 $2" in
  'template ls') if [ "$TEST_TEMPLATE_CACHED" = true ]; then printf '%s\n' "$TEST_TEMPLATE_TAG"; fi ;;
  'template load') exit 0 ;;
  *) exit 1 ;;
esac
`,
			}
			for name, script := range scripts {
				path := filepath.Join(dir, name)
				writeFile(t, path, script)
				if err := os.Chmod(path, 0755); err != nil {
					t.Fatal(err)
				}
			}
			configDir, err := config.ConfigDir()
			if err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(configDir, 0755); err != nil {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(configDir, "config.toml"), "[dotfiles]\nrepository = \"https://example.com/dotfiles.git\"\n")
			got, err := EnsureBuilt(false)
			if err != nil || got != tag {
				t.Fatalf("template result: tag=%s, err=%v", got, err)
			}
			data, err := os.ReadFile(recorded)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.HasPrefix(string(data), "docker build ") {
				t.Fatalf("Docker did not check for updates: %s", data)
			}
			if strings.Contains(string(data), "sbx template load") == cached {
				t.Fatalf("unexpected reload behavior: %s", data)
			}
			entries, err := os.ReadDir(filepath.Join(home, ".agentsb", "build"))
			if err != nil || len(entries) != 0 {
				t.Fatalf("build context was not cleaned: %v, %v", entries, err)
			}
		})
	}
}

func TestInstallDotfiles(t *testing.T) {
	for _, script := range []string{"printf installed > marker", "exit 7"} {
		t.Run(script, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			source := filepath.Join(home, "my dotfiles")
			if err := os.Mkdir(source, 0755); err != nil {
				t.Fatal(err)
			}
			// 設定値の空白・引用符・シェル構文をコードとして実行しない。
			install := "install ' $(touch unexpected).sh"
			writeFile(t, filepath.Join(source, install), script)
			cmd := dotfilesCommand(source, install)
			out, err := cmd.CombinedOutput()
			if strings.HasPrefix(script, "exit") {
				if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 7 {
					t.Fatalf("install failure not propagated: %v\n%s", err, out)
				}
				return
			}
			if err != nil {
				t.Fatalf("install: %v\n%s", err, out)
			}
			data, err := os.ReadFile(filepath.Join(home, "my dotfiles", "marker"))
			if err != nil || string(data) != "installed" {
				t.Fatalf("installer did not run at target: %q, %v", data, err)
			}
		})
	}
}

// Containerfile 内の実際の RUN を、配置済みのテスト用 dotfiles で実行する。
func dotfilesCommand(target, install string) *exec.Cmd {
	start := strings.LastIndex(containerfile, "\nRUN ") + len("\nRUN ")
	script := strings.SplitN(containerfile[start:], "\nFROM ", 2)[0]
	script = strings.ReplaceAll(script, "\\\n", "")
	cmd := exec.Command("sh", "-c", script)
	cmd.Env = append(os.Environ(),
		"DOTFILES_TARGET_PATH="+target,
		"DOTFILES_INSTALL_COMMAND="+install,
	)
	return cmd
}

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_SYSTEM=/dev/null",
		"GIT_AUTHOR_NAME=test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=test",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

// BuildKit の ADD --keep-git-dir=true が作る detached HEAD（および偽の同名タグ）状態から、
// デフォルトブランチのチェックアウトと upstream 設定を補い、引数なし git pull が動くことを確認する。
func TestInstallDotfilesAttachesBranchAndUpstream(t *testing.T) {
	for _, withTag := range []bool{false, true} {
		t.Run(fmt.Sprintf("withTag=%v", withTag), func(t *testing.T) {
			base := t.TempDir()
			origin := filepath.Join(base, "origin")
			if err := os.Mkdir(origin, 0755); err != nil {
				t.Fatal(err)
			}
			runGit(t, origin, "init", "-b", "main")
			writeFile(t, filepath.Join(origin, "install.sh"), "printf ok > marker\n")
			runGit(t, origin, "add", "install.sh")
			runGit(t, origin, "commit", "-m", "initial")

			target := filepath.Join(base, "dotfiles")
			if err := os.Mkdir(target, 0755); err != nil {
				t.Fatal(err)
			}
			runGit(t, target, "-c", "init.defaultBranch=master", "init")
			runGit(t, target, "remote", "add", "origin", "file://"+origin)
			runGit(t, target, "fetch", "-u", "--depth=1", "--", "origin", "refs/heads/main:refs/heads/main")
			runGit(t, target, "checkout", "FETCH_HEAD")
			if withTag {
				// BuildKit は内部 bare キャッシュで refs/tags/<branch> を作り、
				// fetch の自動タグ追従で refs/tags/main が混入する。
				runGit(t, target, "update-ref", "refs/tags/main", "HEAD")
			}
			if err := os.Remove(filepath.Join(target, ".git", "FETCH_HEAD")); err != nil {
				t.Fatal(err)
			}

			cmd := dotfilesCommand(target, "install.sh")
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("dotfiles RUN failed: %v\n%s", err, out)
			}

			if got := runGit(t, target, "symbolic-ref", "--short", "HEAD"); got != "main" {
				t.Fatalf("HEAD branch = %q, want %q", got, "main")
			}
			if got := runGit(t, target, "for-each-ref", "--format=%(refname)", "refs/heads"); got != "refs/heads/main" {
				t.Fatalf("local branches = %q, want %q", got, "refs/heads/main")
			}
			if got := runGit(t, target, "rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{upstream}"); got != "origin/main" {
				t.Fatalf("upstream = %q, want %q", got, "origin/main")
			}

			writeFile(t, filepath.Join(origin, "next.txt"), "pulled")
			runGit(t, origin, "add", "next.txt")
			runGit(t, origin, "commit", "-m", "second")

			runGit(t, target, "pull")
			data, err := os.ReadFile(filepath.Join(target, "next.txt"))
			if err != nil || string(data) != "pulled" {
				t.Fatalf("git pull did not fetch new commit: %q, %v", data, err)
			}
		})
	}
}

// install.sh が ~/.gitconfig を symlink にした場合、実ファイルの [include] へ置き換えることで
// sbx の `git config --file ~/.gitconfig core.excludesFile ...` が dotfiles 側を汚さず、
// dotfiles 側の excludesfile も優先されることを確認する。
func TestInstallDotfilesWrapsGitconfigSymlink(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	dotfiles := filepath.Join(home, "dotfiles")
	if err := os.Mkdir(dotfiles, 0755); err != nil {
		t.Fatal(err)
	}
	origGitconfig := "[user]\n    name = eycjur\n[core]\n    excludesfile = ~/.config/git/ignore\n"
	dotfilesGitconfig := filepath.Join(dotfiles, ".gitconfig")
	writeFile(t, dotfilesGitconfig, origGitconfig)
	writeFile(t, filepath.Join(dotfiles, "install.sh"), "ln -s dotfiles/.gitconfig \"$HOME/.gitconfig\"\n")

	cmd := dotfilesCommand(dotfiles, "install.sh")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("dotfiles RUN failed: %v\n%s", err, out)
	}

	homeGitconfig := filepath.Join(home, ".gitconfig")
	fi, err := os.Lstat(homeGitconfig)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("~/.gitconfig is still a symlink")
	}

	// sbx 起動時と同じ書き換えを再現する。
	runGit(t, home, "config", "--file", homeGitconfig, "core.excludesFile", "/home/agent/.gitignore_template")

	// dotfiles 側の .gitconfig は書き換わっていないこと。
	gotDotfiles, err := os.ReadFile(dotfilesGitconfig)
	if err != nil {
		t.Fatal(err)
	}
	if string(gotDotfiles) != origGitconfig {
		t.Fatalf("dotfiles/.gitconfig was modified:\n%s", gotDotfiles)
	}

	// [include] の後勝ちで dotfiles 側の設定がそのまま有効なこと。
	gotExcludes := runGit(t, home, "config", "--file", homeGitconfig, "--includes", "--get", "core.excludesfile")
	if gotExcludes != "~/.config/git/ignore" {
		t.Fatalf("core.excludesfile = %q, want %q", gotExcludes, "~/.config/git/ignore")
	}
	gotUser := runGit(t, home, "config", "--file", homeGitconfig, "--includes", "--get", "user.name")
	if gotUser != "eycjur" {
		t.Fatalf("user.name = %q, want %q", gotUser, "eycjur")
	}
}

func TestBuildImagePassesConfigAsArgs(t *testing.T) {
	dir := t.TempDir()
	recorded := filepath.Join(dir, "args")
	writeFile(t, filepath.Join(dir, "docker"), `#!/bin/sh
printf '%s\0' "$@" > "$TEST_DOCKER_ARGS"
while [ "$#" -gt 0 ]; do
  if [ "$1" = --iidfile ]; then printf '%s\n' "$TEST_IMAGE_ID" > "$2"; exit; fi
  shift
done
exit 1
`)
	if err := os.Chmod(filepath.Join(dir, "docker"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TEST_DOCKER_ARGS", recorded)
	t.Setenv("TEST_IMAGE_ID", "sha256:"+strings.Repeat("b", 64))
	cfg := config.DotfilesConfig{
		Repository:     "git@example.com:private/dotfiles.git",
		TargetPath:     "~/my ' $(touch unexpected) dotfiles",
		InstallCommand: "install ' $(touch unexpected).sh",
	}
	for _, targetCase := range []struct{ input, want string }{
		{cfg.TargetPath, "/home/agent/my ' $(touch unexpected) dotfiles"},
		{"", "/home/agent/dotfiles"},
		{"~", "/home/agent"},
		{"/opt/dotfiles", "/opt/dotfiles"},
		{"dotfiles", "dotfiles"},
	} {
		t.Run(targetCase.input, func(t *testing.T) {
			cfg.TargetPath = targetCase.input
			if imageID, err := buildImage("Containerfile", dir, true, cfg); err != nil || imageID != os.Getenv("TEST_IMAGE_ID") {
				t.Fatal(err)
			}
			data, err := os.ReadFile(recorded)
			if err != nil {
				t.Fatal(err)
			}
			got := strings.Split(strings.TrimSuffix(string(data), "\x00"), "\x00")
			want := []string{
				"build", "--pull",
				"--build-arg", "DOTFILES_STAGE=with-dotfiles",
				"--build-arg", "DOTFILES_REPOSITORY=" + cfg.Repository,
				"--build-arg", "DOTFILES_TARGET_PATH=" + targetCase.want,
				"--build-arg", "DOTFILES_INSTALL_COMMAND=" + cfg.InstallCommand,
				"--ssh", "default",
				"-f", "Containerfile", "--iidfile", filepath.Join(dir, "image.id"), dir,
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("docker args = %#v, want %#v", got, want)
			}
		})
	}
}
