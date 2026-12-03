// deploy-server: 交叉编译 aly-server-linux-amd64 → SSH 部署到远程 Linux 服务器
//
// 用法: go run deploy-server.go [password]
//   如果不传密码参数，会从 STDIN 或 SSH_ASKPASS 获取
// 前置: 本机已安装 Go + OpenSSH 客户端；WSL 内 docker 可用且镜像已存在
//
//	（默认 golang:1.27.4-bookworm，可用 ALY_GO_IMAGE 覆盖）。
//
// 构建在容器内完成（--rm 用完即毁）：工具链版本由镜像 tag 固定（server/go.mod
// 声明 go 1.27.4），不再依赖宿主 GOPATH/GOROOT 的健康度（本机 XP 轨会把
// GOROOT 指向 1.10.8）。离线构建（--network none + GOPROXY=off）依赖宿主
// 模块缓存。SSH 部署仍在宿主执行。

package main

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"time"
)

const (
	host      = "10.200.4.69"
	user      = "root"
	remoteDir = "/root/lishuangquan/aly/"
	binary    = "aly-server-linux-amd64"
	port      = "7000"

	// 容器构建：镜像内 Go 即 1.27.4（GOTOOLCHAIN=local 禁止自动下载），
	// GOPROXY=off 配合 --network none 强制离线，依赖全部来自宿主缓存。
	defaultGoImage = "golang:1.27.4-bookworm"
	buildEnvArgs   = "-e HOME=/tmp -e GOCACHE=/tmp/gocache -e GOTOOLCHAIN=local " +
		"-e GOPROXY=off -e CGO_ENABLED=0 -e GOPATH=/go " +
		"-e GOOS=linux -e GOARCH=amd64"
)

// const (
// 	host      = "10.96.115.14"
// 	user      = "quartecs"
// 	remoteDir = "/home/quartecs/lishuangquan/zap"
// 	binary    = "aly-server-linux-amd64"
// 	port      = "7000"
// )

var (
	scriptDir string // 仓库根（Windows 绝对路径）
	serverDir string // 仓库 server 目录（Windows）
	localPath string
	goImage   string
	gopath    string // 宿主模块缓存（容器挂载用）
)

func mustInit() {
	var err error
	scriptDir, err = os.Getwd()
	if err != nil {
		scriptDir = "."
	}
	scriptDir, _ = filepath.Abs(scriptDir)

	// 本脚本位于仓库 deploy/ 子目录：当前目录找不到 server 时
	// 回退一级到仓库根（与 deploy-client.go 同一处理，保持从任意工作目录运行均可用）。
	if _, statErr := os.Stat(filepath.Join(scriptDir, "server")); os.IsNotExist(statErr) {
		parent := filepath.Dir(scriptDir)
		if _, pErr := os.Stat(filepath.Join(parent, "server")); pErr == nil {
			scriptDir = parent
		}
	}

	serverDir = filepath.Join(scriptDir, "server")
	localPath = filepath.Join(serverDir, binary)

	goImage = os.Getenv("ALY_GO_IMAGE")
	if goImage == "" {
		goImage = defaultGoImage
	}
	gopath = strings.TrimSpace(os.Getenv("GOPATH"))
	if gopath == "" {
		home, _ := os.UserHomeDir()
		gopath = filepath.Join(home, "go")
	}

	// 与 deploy-publish.go 对齐的前置校验：仓库必须是盘符绝对路径
	//（Docker 只能挂载 /mnt/<盘符>），模块缓存必须已存在（离线构建依赖它；
	// 不存在时 Docker 会静默创建空目录，报出难懂的缺模块错误）。
	if len(scriptDir) < 3 || scriptDir[1] != ':' {
		fmt.Printf("  [ERROR] 仓库路径必须是盘符绝对路径: %s\n", scriptDir)
		os.Exit(1)
	}
	if st, err := os.Stat(filepath.Join(gopath, "pkg", "mod")); err != nil || !st.IsDir() {
		fmt.Printf("  [ERROR] 宿主模块缓存不存在: %s（先在宿主跑一次 go mod download）\n",
			filepath.Join(gopath, "pkg", "mod"))
		os.Exit(1)
	}
}

// winToWsl 把 Windows 盘符路径转换成 WSL/Docker 能识别的 /mnt/<盘符> 路径
// （与 deploy-client.go / deploy-publish.go 同款）。
func winToWsl(winPath string) string {
	if len(winPath) < 2 {
		return winPath
	}
	drive := strings.ToLower(string(winPath[0]))
	rest := strings.ReplaceAll(winPath[2:], "\\", "/")
	return "/mnt/" + drive + rest
}

// shQuote 把任意字符串安全地嵌进 bash 命令串（deploy-client.go 同款，审查 M29）。
func shQuote(s string) string {
	return "'" + strings.Replace(s, "'", `'\''`, -1) + "'"
}

// buildInContainer 在 golang:1.27.4-bookworm 容器里交叉编译 linux/amd64 服务端。
// 源码只读挂载、产物写 /out 再回拷仓库；容器 --rm 用完即毁。
func buildInContainer() error {
	tmpDir, err := os.MkdirTemp("", "aly-server-build-")
	if err != nil {
		return fmt.Errorf("创建临时产物目录失败: %v", err)
	}
	defer os.RemoveAll(tmpDir)
	if len(tmpDir) < 3 || tmpDir[1] != ':' {
		return fmt.Errorf("临时产物目录必须是盘符绝对路径（Docker 只能挂载 /mnt/<盘符>）: %s", tmpDir)
	}

	cmd := "docker run --rm --network none" +
		" " + buildEnvArgs +
		" -w /src/server" +
		" -v " + shQuote(winToWsl(serverDir)+":/src/server:ro") +
		" -v " + shQuote(winToWsl(filepath.Join(gopath, "pkg", "mod"))+":/go/pkg/mod") +
		" -v " + shQuote(winToWsl(tmpDir)+":/out") +
		" " + shQuote(goImage) +
		" go build -trimpath -ldflags=-s -o " + shQuote("/out/"+binary) + " ."
	c := exec.Command("wsl", "bash", "-c", cmd)
	c.Stdout = os.Stdout
	c.Stderr = os.Stderr
	if err := c.Run(); err != nil {
		return fmt.Errorf("容器内构建失败: %v", err)
	}

	// 回拷仓库（名字不变，后续 scp 目标路径依赖它）。同目录临时文件 + Rename
	// 原子替换：失败保留旧产物，不留半成品（deploy-publish.go 同款）。
	in, err := os.Open(filepath.Join(tmpDir, binary))
	if err != nil {
		return err
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(localPath), 0o755); err != nil {
		return err
	}
	tmpDst, err := os.CreateTemp(filepath.Dir(localPath), binary+"-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmpDst.Name()
	if _, err := io.Copy(tmpDst, in); err != nil {
		tmpDst.Close()
		os.Remove(tmpPath)
		return err
	}
	if err := tmpDst.Close(); err != nil {
		os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, localPath); err != nil {
		os.Remove(tmpPath)
		return fmt.Errorf("替换 %s 失败: %v", localPath, err)
	}
	return nil
}

// preflightBuild 在构建前确认 docker 与镜像可用（缺失时给出 pull 提示）。
func preflightBuild() error {
	c := exec.Command("wsl", "bash", "-c", "docker version --format '{{.Server.Version}}'")
	if err := c.Run(); err != nil {
		return fmt.Errorf("WSL 内 docker 不可用（确认已安装 WSL、启动 Docker 并开启 WSL 集成）: %v", err)
	}
	check := exec.Command("wsl", "bash", "-c",
		"docker image inspect "+shQuote(goImage)+" --format '{{.Id}}'")
	if err := check.Run(); err != nil {
		return fmt.Errorf("镜像不存在: %s\n         请先执行: wsl docker pull %s", goImage, goImage)
	}
	return nil
}

// runCmd runs a command, streaming stdout/stderr to the console.
func runCmd(name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

// runCmdInDir runs a command in the given directory.
func runCmdInDir(dir, name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

// sshHostKeyArgs 主机指纹校验策略（审查 M28）。
//
// 旧实现把 7 处全部写成 StrictHostKeyChecking=no：任何中间人都能被接受，
// 内网也难以发现主机被替换。改为 accept-new（首次连接记录指纹，之后不匹配即拒绝），
// 并把 known_hosts 固定到 deploy 目录，换机器时随脚本一起迁移。
func sshHostKeyArgs() []string {
	return []string{
		"-o", "StrictHostKeyChecking=accept-new",
		"-o", "UserKnownHostsFile=" + filepath.Join(scriptDir, "deploy_known_hosts"),
	}
}

// runCmdEnv 带自定义环境变量执行命令（sshpass -e 需要把密码放进环境变量，
// 而不是命令行参数——审查 M28：`sshpass -p <密码>` 会让密码出现在 ps/任务管理器里）。
func runCmdEnv(env []string, name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.Env = env
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

// ── SSH with password ────────────────────────

func sshBackground(password string, args ...string) error {
	// Prefer sshpass if available
	if _, err := exec.LookPath("sshpass"); err == nil {
		allArgs := append([]string{"-e", "ssh", "-f"}, args...)
		allArgs = append(allArgs, sshHostKeyArgs()...)
		cmd := exec.Command("sshpass", allArgs...)
		cmd.Env = append(os.Environ(), "SSHPASS="+password)
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		return cmd.Start() // fire and forget
	}

	// Fallback: SSH_ASKPASS with temporary script
	askpassFile, cleanup, err := createAskPass(password)
	if err != nil {
		return fmt.Errorf("SSH_ASKPASS setup failed: %w", err)
	}
	// delay cleanup: SSH needs the askpass script to exist during authentication
	go func() {
		time.Sleep(5 * time.Second)
		cleanup()
	}()

	env := append(os.Environ(),
		"SSH_ASKPASS="+askpassFile,
		"SSH_ASKPASS_REQUIRE=force",
		"DISPLAY=dummy",
	)

	allArgs := append([]string{"ssh", "-f"}, sshHostKeyArgs()...)
	allArgs = append(allArgs, "-o", "BatchMode=no")
	allArgs = append(allArgs, args...)
	cmd := exec.Command(allArgs[0], allArgs[1:]...)
	cmd.Env = env
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Start() // fire and forget
}

func sshWithPassword(password string, args ...string) error {
	// Prefer sshpass if available
	if _, err := exec.LookPath("sshpass"); err == nil {
		allArgs := append([]string{"-e", "ssh"}, args...)
		allArgs = append(allArgs, sshHostKeyArgs()...)
		return runCmdEnv(append(os.Environ(), "SSHPASS="+password), "sshpass", allArgs...)
	}

	// Fallback: SSH_ASKPASS with temporary script
	askpassFile, cleanup, err := createAskPass(password)
	if err != nil {
		return fmt.Errorf("SSH_ASKPASS setup failed: %w", err)
	}
	defer cleanup()

	env := append(os.Environ(),
		"SSH_ASKPASS="+askpassFile,
		"SSH_ASKPASS_REQUIRE=force",
		"DISPLAY=dummy",
	)

	allArgs := append([]string{"ssh"}, sshHostKeyArgs()...)
	allArgs = append(allArgs, "-o", "BatchMode=no")
	allArgs = append(allArgs, args...)
	cmd := exec.Command(allArgs[0], allArgs[1:]...)
	cmd.Env = env
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

func scpWithPassword(password, src, dst string) error {
	// Prefer sshpass if available
	if _, err := exec.LookPath("sshpass"); err == nil {
		allArgs := append([]string{"-e", "scp"}, sshHostKeyArgs()...)
		allArgs = append(allArgs, src, dst)
		return runCmdEnv(append(os.Environ(), "SSHPASS="+password), "sshpass", allArgs...)
	}

	// Fallback: SSH_ASKPASS
	askpassFile, cleanup, err := createAskPass(password)
	if err != nil {
		return fmt.Errorf("SSH_ASKPASS setup failed: %w", err)
	}
	defer cleanup()

	env := append(os.Environ(),
		"SSH_ASKPASS="+askpassFile,
		"SSH_ASKPASS_REQUIRE=force",
		"DISPLAY=dummy",
	)

	allArgs := append([]string{"scp"}, sshHostKeyArgs()...)
	allArgs = append(allArgs, src, dst)
	cmd := exec.Command(allArgs[0], allArgs[1:]...)
	cmd.Env = env
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

// escapeBatchEcho 转义写进 .bat 的 `echo` 参数（审查 M28）。
//
// 旧实现直接 `echo <password>`：密码含 & | < > ^ 会被 cmd 当命令分隔符执行，
// 含 % 会做变量展开（如 100%PATH%）。逐字符加 ^ 转义、% 双写。
func escapeBatchEcho(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch r {
		case '&', '|', '<', '>', '^', '(', ')':
			b.WriteByte('^')
		case '%':
			b.WriteByte('%')
		}
		b.WriteRune(r)
	}
	return b.String()
}

// createAskPass writes a temporary .bat script that echoes the password.
// Returns (path, cleanup, error).
func createAskPass(password string) (string, func(), error) {
	f, err := os.CreateTemp("", "sshpass-*.bat")
	if err != nil {
		return "", nil, err
	}
	// Windows batch: @echo off + echo <escaped password>
	content := "@echo off\r\necho " + escapeBatchEcho(password) + "\r\n"
	if _, err := f.WriteString(content); err != nil {
		f.Close()
		os.Remove(f.Name())
		return "", nil, err
	}
	f.Close()
	cleanup := func() { os.Remove(f.Name()) }
	return f.Name(), cleanup, nil
}

// getPassword reads password from arg or stdin.
func getPassword() (string, error) {
	if len(os.Args) > 1 {
		return os.Args[1], nil
	}

	fmt.Printf("Password for %s@%s: ", user, host)
	reader := bufio.NewReader(os.Stdin)
	pass, err := reader.ReadString('\n')
	if err != nil {
		return "", err
	}
	return strings.TrimRight(pass, "\r\n"), nil
}

func main() {
	mustInit()
	password, err := getPassword()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to read password: %v\n", err)
		os.Exit(1)
	}

	// ── Step 1: Build (in container) ─────────
	fmt.Println(strings.Repeat("=", 50))
	fmt.Printf("  [1/5] Preflight (docker / image) ...\n")
	if err := preflightBuild(); err != nil {
		fmt.Printf("[ERROR] %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("  image=%s\n", goImage)
	fmt.Printf("  [1/5] Building %s (linux/amd64, in container) ...\n", binary)
	if err := buildInContainer(); err != nil {
		fmt.Printf("[ERROR] Build failed: %v\n", err)
		os.Exit(1)
	}
	info, _ := os.Stat(localPath)
	sizeMB := float64(info.Size()) / 1024 / 1024
	fmt.Printf("       Build OK (%.1f MB)\n\n", sizeMB)

	// Ignore SIGINT during SSH operations so Ctrl+C doesn't leave orphaned connections
	signal.Ignore(os.Interrupt)
	defer signal.Reset(os.Interrupt)

	// ── Step 2: Kill old process ─────────────
	fmt.Printf("[2/5] Stopping port %s ...\n", port)
	stopCmd := fmt.Sprintf(
		"pids=$(lsof -ti :%s); "+
			"if [ -n \"$pids\" ]; then "+
			"  kill -TERM $pids 2>/dev/null; "+
			"  for i in $(seq 1 5); do "+
			"    sleep 1; "+
			"    if ! kill -0 $pids 2>/dev/null; then break; fi; "+
			"  done; "+
			"  kill -9 $pids 2>/dev/null; "+
			"fi; "+
			"sleep 1; echo OK",
		port,
	)
	if err := sshWithPassword(password, user+"@"+host, stopCmd); err != nil {
		fmt.Printf("[WARN] Stop command had issues: %v\n", err)
	}
	fmt.Println("       done")

	// ── Step 3: Upload ───────────────────────
	fmt.Println("[3/5] Uploading ...")
	if err := scpWithPassword(password, localPath,
		fmt.Sprintf("%s@%s:%s/%s", user, host, remoteDir, binary)); err != nil {
		fmt.Printf("[ERROR] Upload failed: %v\n", err)
		os.Exit(1)
	}
	fmt.Println("       Upload OK")

	// ── Step 4: chmod ────────────────────────
	fmt.Println("[4/5] chmod +x ...")
	if err := sshWithPassword(password, user+"@"+host,
		"chmod +x "+remoteDir+"/"+binary); err != nil {
		fmt.Printf("[ERROR] chmod failed: %v\n", err)
		os.Exit(1)
	}
	fmt.Println("       done")

	// ── Step 5: Start (detached) ─────────────
	fmt.Println("[5/5] Starting server (detached) ...")
	startCmd := fmt.Sprintf(
		"cd %s && nohup ./%s -p %s </dev/null >/dev/null 2>&1",
		remoteDir, binary, port,
	)
	if err := sshBackground(password, user+"@"+host, startCmd); err != nil {
		fmt.Printf("[ERROR] Start failed: %v\n", err)
		os.Exit(1)
	}
	fmt.Println("       done")

	// ── Verify ───────────────────────────────
	verifyCmd := fmt.Sprintf("lsof -i :%s 2>/dev/null | head -2", port)
	// For verification, we just run a simple ssh command
	// 审查 M28：与其它路径同款——密码只走环境变量、主机指纹用 accept-new
	verifyArgs := append([]string{"-e", "ssh"}, sshHostKeyArgs()...)
	verifyArgs = append(verifyArgs, user+"@"+host, verifyCmd)
	verify := exec.Command("sshpass", verifyArgs...)
	verify.Env = append(os.Environ(), "SSHPASS="+password)
	verify.Stdout = os.Stdout
	verify.Stderr = os.Stderr

	// Fallback to SSH_ASKPASS if sshpass not available
	if _, err := exec.LookPath("sshpass"); err != nil {
		askpassFile, cleanup, err := createAskPass(password)
		if err == nil {
			defer cleanup()
			args := append([]string{"ssh"}, sshHostKeyArgs()...)
			args = append(args, "-o", "BatchMode=no", user+"@"+host, verifyCmd)
			verify = exec.Command(args[0], args[1:]...)
			verify.Env = append(os.Environ(),
				"SSH_ASKPASS="+askpassFile,
				"SSH_ASKPASS_REQUIRE=force",
				"DISPLAY=dummy",
			)
		}
	}
	// Best effort verify — don't fail on verify error
	_ = verify.Run()

	fmt.Println(strings.Repeat("=", 50))
	fmt.Println("  Deploy success! Check port 7000 manually if needed.")
	fmt.Println(strings.Repeat("=", 50))
}
