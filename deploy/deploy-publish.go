// deploy-publish: 本地一键构建发布组件（Windows 专用，个人开发机口径）
//
// 用法: go run deploy-publish.go
// 前置: Windows 已安装 WSL 且 WSL 内 docker 可用；编译镜像已存在
//
//	（默认 golang:1.27.4-bookworm，可用 ALY_GO_IMAGE 覆盖）；
//	宿主机已安装 dotnet SDK（publish-gui-csharp 为历史实现，仍本地构建）。
//
// 执行顺序与产物落位（产物名不变——桌面快捷方式与 GUI findCLI 依赖这些名字）：
//
//  1. 预检：仓库根 / 盘符路径 / docker / 镜像
//  2. publish-cli     → golang:1.27.4-bookworm 容器内构建（--rm，用完即毁）
//     aly-publish.exe 回拷 publish/publish-cli/（GUI findCLI
//     实际使用的位置）、publish-gui-csharp 的 net8.0 输出目录、
//     publish-gui-go 的 build/windows-amd64/
//  3. publish-gui-csharp → 宿主 dotnet build（仅刷新 net8.0 输出目录）
//  4. publish-gui-go  → golang:1.27.4-bookworm 容器内构建（--rm）
//     AlyPublish.exe 回拷 publish-gui-go/build/windows-amd64/
//  5. 客户端 exe 拷贝 → deploy-client.bat 的产物（存在才拷，缺失仅 WARN）
//
// 为什么用容器而不是宿主机 Go：工具链版本（go.mod 口径 1.27.4）由镜像 tag 固定，
// 宿主 GOPATH/GOROOT 污染（XP 轨的 1.10.8）不再影响发布组件构建；容器 --rm
// 用完即毁，不残留。离线构建（--network none + GOPROXY=off）依赖宿主模块缓存。
//
// 环境变量（均可省略）：
//
//	ALY_GO_IMAGE   编译镜像，默认 golang:1.27.4-bookworm，需为 go1.27.x
//	ALY_BUILD_DIR  临时产物目录的父目录，默认系统 TEMP；
//	               必须是 Docker 能挂载的盘符路径（不能是 WSL 内部路径）
package main

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const (
	defaultGoImage = "golang:1.27.4-bookworm"

	// 容器内路径：源码只读挂在 /src 下，产物写 /out，模块缓存挂 /go/pkg/mod。
	containerOutDir = "/out"

	// 构建环境：
	//   GOTOOLCHAIN=local —— 镜像内 Go 即 1.27.4，禁止容器内自动下载工具链
	//   GOPROXY=off       —— 配合 --network none 强制离线，依赖全部来自宿主缓存
	//   HOME/GOCACHE 指 /tmp —— 缓存只落容器内，不污染挂载目录
	//   GOPATH=/go        —— 模块缓存挂载点（读写，构建需要写缓存锁文件）
	buildEnvArgs = "-e HOME=/tmp -e GOCACHE=/tmp/gocache -e GOTOOLCHAIN=local " +
		"-e GOPROXY=off -e CGO_ENABLED=0 -e GOPATH=/go"

	// publish-cli / publish-gui-go 的目标平台。
	winEnvArgs = "-e GOOS=windows -e GOARCH=amd64"

	// 仓库内相对路径（publish-cli 模块与 GUI 各输出目录）。
	cliRel      = "publish/publish-cli"
	guiGoRel    = "publish/publish-gui-go"
	guiGoOutRel = "publish/publish-gui-go/build/windows-amd64"
	guiCsOutRel = "publish/publish-gui-csharp/src/AlyPublish/bin/Debug/net8.0"

	// 产物名（严格不变：桌面快捷方式与 GUI findCLI 依赖）。
	cliArtifact   = "aly-publish.exe"
	guiGoArtifact = "AlyPublish.exe"
)

var (
	scriptDir string // 仓库根（Windows 绝对路径）
	outDir    string // 临时产物目录（Windows，Docker 可挂载的盘符路径）
	goImage   string
	gopath    string // 宿主模块缓存（用于容器挂载）
)

// envOrDefault 读环境变量，空则返回默认值（与 deploy-client.go 同款）。
func envOrDefault(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// requireDrivePath 断言 p 是盘符绝对路径：Docker 只能挂载 /mnt/<盘符>，
// WSL 内部路径与 UNC 路径都会被拼成不可用（甚至静默为空）的挂载。
func requireDrivePath(p, label string) error {
	if len(p) < 3 || p[1] != ':' {
		return fmt.Errorf("%s 必须是盘符绝对路径（Docker 只能挂载 /mnt/<盘符>）：%s", label, p)
	}
	return nil
}

// mustInit 解析仓库根、宿主 GOPATH 与临时产物目录。
func mustInit() error {
	wd, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("读取当前目录失败: %v", err)
	}
	scriptDir, err = filepath.Abs(wd)
	if err != nil {
		return fmt.Errorf("解析仓库根路径失败: %v", err)
	}

	// 本脚本位于仓库 deploy/ 子目录：当前目录找不到 publish/publish-cli 时
	// 回退一级到仓库根（与 deploy-client.go 同一处理，任意工作目录均可运行）。
	if _, statErr := os.Stat(filepath.Join(scriptDir, cliRel)); os.IsNotExist(statErr) {
		parent := filepath.Dir(scriptDir)
		if _, pErr := os.Stat(filepath.Join(parent, cliRel)); pErr == nil {
			scriptDir = parent
		}
	}

	goImage = envOrDefault("ALY_GO_IMAGE", defaultGoImage)

	gopath = strings.TrimSpace(os.Getenv("GOPATH"))
	if gopath == "" {
		home, _ := os.UserHomeDir()
		gopath = filepath.Join(home, "go")
	}
	if st, statErr := os.Stat(filepath.Join(gopath, "pkg", "mod")); statErr != nil || !st.IsDir() {
		return fmt.Errorf("宿主模块缓存不存在: %s（先在宿主跑一次 go mod download）",
			filepath.Join(gopath, "pkg", "mod"))
	}

	// 临时产物目录必须落在宿主的盘符路径上：Docker 只能挂载 /mnt/<盘符>。
	buildBase := envOrDefault("ALY_BUILD_DIR", "")
	if buildBase != "" {
		if buildBase, err = filepath.Abs(buildBase); err != nil {
			return fmt.Errorf("ALY_BUILD_DIR 无效: %v", err)
		}
		if err := requireDrivePath(buildBase, "ALY_BUILD_DIR"); err != nil {
			return err
		}
	}
	if outDir, err = os.MkdirTemp(buildBase, "aly-publish-build-"); err != nil {
		return fmt.Errorf("创建临时产物目录失败: %v", err)
	}
	if err := requireDrivePath(outDir, "临时产物目录"); err != nil {
		os.RemoveAll(outDir)
		outDir = ""
		return err
	}
	return nil
}

// wsl 在默认 WSL 发行版里执行一条 bash 命令，输出直通终端。
func wsl(cmd string) error {
	c := exec.Command("wsl", "bash", "-c", cmd)
	c.Stdout = os.Stdout
	c.Stderr = os.Stderr
	return c.Run()
}

// wslOutput 执行命令并取回 stdout（stderr 仍直通终端）。
func wslOutput(cmd string) (string, error) {
	c := exec.Command("wsl", "bash", "-c", cmd)
	c.Stderr = os.Stderr
	out, err := c.Output()
	return strings.TrimSpace(string(out)), err
}

// winToWsl 把 Windows 盘符路径转换成 WSL/Docker 能识别的 /mnt/<盘符> 路径。
func winToWsl(winPath string) string {
	if len(winPath) < 2 {
		return winPath
	}
	drive := strings.ToLower(string(winPath[0]))
	rest := strings.ReplaceAll(winPath[2:], "\\", "/")
	return "/mnt/" + drive + rest
}

// shQuote 把任意字符串安全地嵌进 bash 命令串（deploy-client.go 同款，审查 M29）。
// 单引号包裹，内部单引号按 POSIX 约定「闭合-转义-重开」。
func shQuote(s string) string {
	return "'" + strings.Replace(s, "'", `'\''`, -1) + "'"
}

// preflight 在动任何产物之前确认能力齐备：路径、docker、镜像、镜像内 Go 版本。
func preflight() error {
	if err := requireDrivePath(scriptDir, "仓库路径"); err != nil {
		return err
	}
	for _, rel := range []string{cliRel, guiGoRel} {
		if _, err := os.Stat(filepath.Join(scriptDir, rel)); err != nil {
			return fmt.Errorf("找不到源码目录: %s", filepath.Join(scriptDir, rel))
		}
	}

	if _, err := wslOutput("docker version --format '{{.Server.Version}}'"); err != nil {
		return fmt.Errorf("WSL 内 docker 不可用（确认已安装 WSL、启动 Docker 并开启 WSL 集成）: %v", err)
	}

	if _, err := wslOutput("docker image inspect " + shQuote(goImage) + " --format '{{.Id}}'"); err != nil {
		return fmt.Errorf("镜像不存在: %s\n"+
			"         请先执行: wsl docker pull %s", goImage, goImage)
	}

	goVer, err := wslOutput("docker run --rm --network none " + shQuote(goImage) + " go version")
	if err != nil {
		return fmt.Errorf("镜像内无法运行 go: %v", err)
	}
	// go.mod 口径 1.27.4：镜像内工具链必须精确匹配（容器内 GOTOOLCHAIN=local
	// 禁止自动下载），publish-cli（go 1.25.0）用更高版本构建合法。
	if !strings.HasPrefix(goVer, "go version go1.27.4") {
		return fmt.Errorf("镜像内的 Go 版本不是 go1.27.4（实际: %s）；"+
			"server/publish-gui-go/go.mod 声明 go 1.27.4，需用 golang:1.27.4-bookworm 镜像", goVer)
	}

	fmt.Printf("         image=%s (%s)\n", goImage, goVer)
	return nil
}

// buildInContainer 在容器里编译一个 module（源码只读挂载，离线构建）。
//
// modRel 是仓库内模块目录（挂到 /src/<名字>），ldflags 与 -trimpath 按调用方
// 传入，产物固定写 /out/<name>。容器 --rm 用完即毁。
func buildInContainer(modRel, ldflags, outName string) error {
	src := filepath.Join(scriptDir, modRel)
	// 容器内工作目录取模块目录名，避免同名模块互相踩挂载点。
	modName := filepath.Base(modRel)
	// ldflags 形如 "-s" 或 "-trimpath -ldflags=-H=windowsgui"：调用方直接给
	// 完整 go build 参数（不含 go build 本体与 -o），避免二次转义出错。
	args := "go build " + ldflags + " -o " + shQuote(containerOutDir+"/"+outName) + " ."
	cmd := "docker run --rm --network none" +
		" " + buildEnvArgs +
		" " + winEnvArgs +
		" -w " + shQuote("/src/"+modName) +
		" -v " + shQuote(winToWsl(src)+":/src/"+modName+":ro") +
		" -v " + shQuote(winToWsl(filepath.Join(gopath, "pkg", "mod"))+":/go/pkg/mod") +
		" -v " + shQuote(winToWsl(outDir)+":"+containerOutDir) +
		" " + shQuote(goImage) +
		" " + args
	return wsl(cmd)
}

// buildCLI 构建 publish-cli 并回拷到三个落位。
func buildCLI() error {
	fmt.Println("         building aly-publish.exe (publish-cli) ...")
	if err := buildInContainer(cliRel, "-ldflags=-s", cliArtifact); err != nil {
		return fmt.Errorf("构建 publish-cli 失败: %v", err)
	}
	src := filepath.Join(outDir, cliArtifact)
	st, err := os.Stat(src)
	if err != nil {
		return fmt.Errorf("产物缺失: %s: %v", cliArtifact, err)
	}
	fmt.Printf("         OK %.1fMB\n", float64(st.Size())/1024/1024)

	targets := []string{
		filepath.Join(scriptDir, cliRel),      // GUI findCLI 实际使用
		filepath.Join(scriptDir, guiCsOutRel), // C# 历史版输出目录
		filepath.Join(scriptDir, guiGoOutRel), // GUI-go 输出目录
	}
	for _, dst := range targets {
		if err := os.MkdirAll(dst, 0o755); err != nil {
			return fmt.Errorf("创建目标目录失败: %s: %v", dst, err)
		}
		if err := copyFile(src, filepath.Join(dst, cliArtifact)); err != nil {
			return err
		}
		fmt.Printf("         OK %s\n", filepath.Join(dst, cliArtifact))
	}
	return nil
}

// buildGuiCsharp 宿主 dotnet 构建历史 C# 版（仅刷新 net8.0 输出目录）。
func buildGuiCsharp() error {
	proj := filepath.Join(scriptDir, "publish", "publish-gui-csharp",
		"src", "AlyPublish", "AlyPublish.csproj")
	if _, err := os.Stat(proj); err != nil {
		return fmt.Errorf("找不到工程文件: %s", proj)
	}
	c := exec.Command("dotnet", "build", proj, "--nologo")
	c.Dir = filepath.Dir(proj)
	c.Stdout = os.Stdout
	c.Stderr = os.Stderr
	if err := c.Run(); err != nil {
		return fmt.Errorf("构建 publish-gui-csharp 失败: %v", err)
	}
	return nil
}

// buildGuiGo 构建 publish-gui-go 并回拷（含 GUI 本体）。
func buildGuiGo() error {
	fmt.Println("         building AlyPublish.exe (publish-gui-go) ...")
	if err := buildInContainer(guiGoRel,
		"-trimpath -ldflags=-H=windowsgui", guiGoArtifact); err != nil {
		return fmt.Errorf("构建 publish-gui-go 失败: %v", err)
	}
	src := filepath.Join(outDir, guiGoArtifact)
	st, err := os.Stat(src)
	if err != nil {
		return fmt.Errorf("产物缺失: %s: %v", guiGoArtifact, err)
	}
	fmt.Printf("         OK %.1fMB\n", float64(st.Size())/1024/1024)

	dst := filepath.Join(scriptDir, guiGoOutRel)
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return fmt.Errorf("创建目标目录失败: %s: %v", dst, err)
	}
	if err := copyFile(src, filepath.Join(dst, guiGoArtifact)); err != nil {
		return err
	}
	fmt.Printf("         OK %s\n", filepath.Join(dst, guiGoArtifact))
	return nil
}

// copyClientArtifacts 把 deploy-client.bat 的产物拷进 GUI-go 输出目录
// （存在才拷，缺失仅 WARN——deploy-publish 不负责构建 XP 轨客户端）。
func copyClientArtifacts() error {
	dst := filepath.Join(scriptDir, guiGoOutRel)
	pairs := []string{
		filepath.Join("client", "aly-client", "aly-client.exe"),
		filepath.Join("client", "aly-client-ui", "aly-client-winui", "aly-client-ui.exe"),
	}
	for _, rel := range pairs {
		src := filepath.Join(scriptDir, rel)
		if _, err := os.Stat(src); err != nil {
			fmt.Printf("         [WARN] %s not found; run deploy/deploy-client.bat first\n", rel)
			continue
		}
		if err := copyFile(src, filepath.Join(dst, filepath.Base(rel))); err != nil {
			return err
		}
		fmt.Printf("         OK %s\n", filepath.Join(dst, filepath.Base(rel)))
	}
	return nil
}

// copyFile 复制单个文件：先写同目录临时文件，成功后 os.Rename 原子替换
// （Windows 上是 MoveFileEx(REPLACE_EXISTING)）。任何一步失败（含目标被占用
// —— exe 正在运行）都保留旧产物、清掉临时文件，绝不留下半成品。
func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dst), filepath.Base(dst)+"-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if _, err := io.Copy(tmp, in); err != nil {
		tmp.Close()
		os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, dst); err != nil {
		os.Remove(tmpPath)
		return fmt.Errorf("替换 %s 失败（目标可能正在运行）: %v", dst, err)
	}
	return nil
}

func run() error {
	fmt.Println(strings.Repeat("=", 50))
	fmt.Printf("  aly-publish local build (%s)\n", goImage)

	fmt.Println("  [1/5] Preflight (path / docker / image / go version) ...")
	if err := preflight(); err != nil {
		return err
	}
	fmt.Print("  Done\n\n")

	fmt.Println("  [2/5] Building publish-cli (docker) ...")
	if err := buildCLI(); err != nil {
		return err
	}
	fmt.Print("  OK\n\n")

	fmt.Println("  [3/5] Building publish-gui-csharp (host dotnet) ...")
	if err := buildGuiCsharp(); err != nil {
		return err
	}
	fmt.Print("  OK\n\n")

	fmt.Println("  [4/5] Building publish-gui-go (docker) ...")
	if err := buildGuiGo(); err != nil {
		return err
	}
	fmt.Print("  OK\n\n")

	fmt.Println("  [5/5] Copying client artifacts (aly-client / aly-client-ui) ...")
	if err := copyClientArtifacts(); err != nil {
		return err
	}
	fmt.Print("  Done\n\n")

	fmt.Println(strings.Repeat("=", 50))
	fmt.Println("  All artifacts deployed:")
	fmt.Printf("    %s\n", filepath.Join(scriptDir, cliRel, cliArtifact))
	fmt.Printf("    %s\n", filepath.Join(scriptDir, guiCsOutRel, cliArtifact))
	fmt.Printf("    %s\n", filepath.Join(scriptDir, guiGoOutRel, cliArtifact))
	fmt.Printf("    %s\n", filepath.Join(scriptDir, guiGoOutRel, guiGoArtifact))
	fmt.Println(strings.Repeat("=", 50))
	return nil
}

func main() {
	if err := mustInit(); err != nil {
		fmt.Printf("  [ERROR] %v\n", err)
		os.Exit(1)
	}

	err := run()

	// 临时目录只存本次产物：无论成败都清理（清理失败不改变退出码）。
	if outDir != "" {
		if rmErr := os.RemoveAll(outDir); rmErr != nil {
			fmt.Printf("  [WARN] clean temp dir failed: %v\n", rmErr)
		}
	}

	if err != nil {
		fmt.Printf("  [ERROR] %v\n", err)
		os.Exit(1)
	}
}
