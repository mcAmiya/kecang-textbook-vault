package localapp

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const (
	defaultUpdateInstallTimeout = 3 * time.Minute
	maxUpdateArchiveBytes       = int64(128 << 20)
	maxUpdateExecutableBytes    = int64(128 << 20)
)

type updateInstallProgress struct {
	State    string
	Message  string
	Progress int
}

type updateProgressFunc func(state string, progress int, message string)

func activeUpdateInstallState(state string) bool {
	return state == "downloading" || state == "verifying" || state == "installing" || state == "restarting"
}

// withUpdateInstallProgress overlays the in-process installer state on a cached
// release check. Install state is never read from GitHub or from the browser.
func (a *App) withUpdateInstallProgress(status UpdateStatus) UpdateStatus {
	a.updateInstallMu.Lock()
	defer a.updateInstallMu.Unlock()
	if a.updateInstall.State != "" {
		status.InstallState = a.updateInstall.State
		status.InstallMessage = a.updateInstall.Message
		status.InstallProgress = a.updateInstall.Progress
	}
	return status
}

func (a *App) setUpdateInstallProgress(state string, progress int, message string) {
	a.updateInstallMu.Lock()
	a.updateInstall = updateInstallProgress{State: state, Message: message, Progress: progress}
	a.updateInstallMu.Unlock()
}

func updateCurrentExecutable() (string, error) {
	executable, err := os.Executable()
	if err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(executable); err == nil {
		executable = resolved
	}
	return executable, nil
}

func (a *App) handleUpdateInstall(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, http.MethodPost)
		return
	}
	status, code, message := a.startUpdateInstall()
	if message != "" {
		writeJSON(w, code, map[string]string{"error": message})
		return
	}
	writeJSON(w, code, status)
}

func (a *App) startUpdateInstall() (UpdateStatus, int, string) {
	a.updateMu.Lock()
	base := a.updateState
	a.updateMu.Unlock()
	if base.Status != "available" || !base.Available || !base.CanInstall {
		return a.withUpdateInstallProgress(base), http.StatusConflict, "当前没有可校验并自动安装的更新，请先重新检查更新。"
	}

	a.updateInstallMu.Lock()
	if activeUpdateInstallState(a.updateInstall.State) {
		a.updateInstallMu.Unlock()
		return a.withUpdateInstallProgress(base), http.StatusOK, ""
	}
	a.updateInstall = updateInstallProgress{State: "downloading", Message: "正在准备下载更新包…"}
	a.updateInstallMu.Unlock()

	executableFn := a.updateExecutableFn
	if executableFn == nil {
		executableFn = updateCurrentExecutable
	}
	executable, err := executableFn()
	if err != nil {
		a.setUpdateInstallProgress("error", 0, "无法确定当前课藏程序的位置，已取消更新；旧版本仍可使用。")
		return a.withUpdateInstallProgress(base), http.StatusInternalServerError, "无法确定当前课藏程序的位置，已取消更新。"
	}
	ctx, cancel := context.WithTimeout(context.Background(), a.updateInstallTimeout)
	go func() {
		defer cancel()
		a.runUpdateInstall(ctx, executable, base)
	}()
	return a.withUpdateInstallProgress(base), http.StatusAccepted, ""
}

func (a *App) runUpdateInstall(ctx context.Context, executable string, status UpdateStatus) {
	a.setUpdateInstallProgress("downloading", 0, "正在下载更新包…")
	prepare := a.updatePrepareFn
	if prepare == nil {
		prepare = a.prepareUpdate
	}
	report := func(state string, progress int, message string) {
		if state == "" {
			state = "downloading"
		}
		a.setUpdateInstallProgress(state, progress, message)
	}
	staged, cleanup, err := prepare(ctx, executable, status, report)
	if cleanup != nil {
		defer cleanup()
	}
	if err != nil {
		a.setUpdateInstallProgress("error", 0, err.Error()+"；旧版本仍可正常使用。")
		return
	}
	a.setUpdateInstallProgress("installing", 100, "下载与校验已完成，正在替换旧版本…")
	replace := a.updateReplaceFn
	if replace == nil {
		replace = replaceUpdateExecutable
	}
	if err := replace(executable, staged); err != nil {
		a.setUpdateInstallProgress("error", 0, err.Error()+"；旧版本仍可正常使用。")
		return
	}
	a.setUpdateInstallProgress("restarting", 100, "更新已安装，正在自动重启课藏…")
	if a.updateReady != nil {
		a.updateReady(status.LatestVersion)
		return
	}
	a.setUpdateInstallProgress("error", 100, "更新已安装，但此环境无法自动重启，请手动重新打开课藏")
}

func (a *App) prepareUpdate(ctx context.Context, executable string, status UpdateStatus, report updateProgressFunc) (string, func(), error) {
	assetName := updateAssetName(runtime.GOOS, runtime.GOARCH)
	if status.LatestVersion == "" || status.DownloadName != assetName || status.AssetSHA256 == "" || validReleaseAssetURL(status.DownloadURL, a.updateRepository, assetName) == "" {
		return "", nil, errors.New("更新包信息不完整或来源不可信，已取消安装")
	}
	if _, err := os.Stat(executable); err != nil {
		return "", nil, errors.New("找不到当前课藏程序，已取消安装")
	}
	workDir, err := os.MkdirTemp(filepath.Dir(executable), ".kecang-update-*")
	if err != nil {
		return "", nil, errors.New("课藏所在文件夹不可写，无法准备更新；请将它移到有写入权限的普通文件夹后重试")
	}
	cleanup := func() { _ = os.RemoveAll(workDir) }
	ok := false
	defer func() {
		if !ok {
			cleanup()
		}
	}()

	archivePath := filepath.Join(workDir, assetName)
	if err := downloadUpdateArchive(ctx, a.updateInstallClient, status.DownloadURL, assetName, status.AssetSHA256, archivePath, report); err != nil {
		return "", nil, err
	}
	if report != nil {
		report("verifying", 100, "正在解压当前平台的更新程序…")
	}
	extractedDir := filepath.Join(workDir, "extracted")
	if err := os.Mkdir(extractedDir, 0o700); err != nil {
		return "", nil, errors.New("无法准备临时目录，已取消安装")
	}
	staged, err := extractUpdateExecutable(archivePath, extractedDir, assetName)
	if err != nil {
		return "", nil, err
	}
	if report != nil {
		report("verifying", 100, "正在检查新版本是否可以运行…")
	}
	if err := verifyUpdateExecutable(ctx, staged, status.LatestVersion); err != nil {
		return "", nil, err
	}
	ok = true
	return staged, cleanup, nil
}

func downloadUpdateArchive(ctx context.Context, client *http.Client, rawURL, assetName, expectedSHA, destination string, report updateProgressFunc) error {
	if client == nil {
		client = &http.Client{}
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return errors.New("更新包地址无效，已取消安装")
	}
	request.Header.Set("Accept", "application/octet-stream")
	request.Header.Set("User-Agent", "kecang-updater/"+assetName)
	response, err := client.Do(request)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return errors.New("下载更新包超时，已取消安装")
		}
		return errors.New("下载更新包失败，已取消安装")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("更新包下载服务暂时不可用（HTTP %d），已取消安装", response.StatusCode)
	}
	if response.ContentLength > maxUpdateArchiveBytes {
		return errors.New("更新包异常地大，已取消安装")
	}
	file, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return errors.New("无法保存更新包，已取消安装")
	}
	hash := sha256.New()
	buffer := make([]byte, 32*1024)
	written := int64(0)
	lastPercent := -1
	for {
		read, readErr := response.Body.Read(buffer)
		if read > 0 {
			if written+int64(read) > maxUpdateArchiveBytes {
				_ = file.Close()
				return errors.New("更新包超过大小上限，已取消安装")
			}
			if _, err := file.Write(buffer[:read]); err != nil {
				_ = file.Close()
				return errors.New("写入更新包失败，已取消安装")
			}
			_, _ = hash.Write(buffer[:read])
			written += int64(read)
			if response.ContentLength > 0 && report != nil {
				percent := int(written * 100 / response.ContentLength)
				if percent > 100 {
					percent = 100
				}
				if percent != lastPercent {
					lastPercent = percent
					report("downloading", percent, fmt.Sprintf("正在下载更新包… %d%%", percent))
				}
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			_ = file.Close()
			if errors.Is(readErr, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return errors.New("下载更新包超时，已取消安装")
			}
			return errors.New("读取更新包失败，已取消安装")
		}
	}
	if err := file.Close(); err != nil {
		return errors.New("保存更新包失败，已取消安装")
	}
	actual := strings.ToLower(hex.EncodeToString(hash.Sum(nil)))
	if actual != strings.ToLower(expectedSHA) {
		return errors.New("更新包 SHA-256 校验失败，文件可能损坏或被替换，已取消安装")
	}
	return nil
}

func updateArchiveMemberName(assetName string) string {
	if strings.HasSuffix(assetName, ".zip") {
		return "kecang.exe"
	}
	return "kecang"
}

func extractUpdateExecutable(archivePath, destinationDir, assetName string) (string, error) {
	memberName := updateArchiveMemberName(assetName)
	destination := filepath.Join(destinationDir, memberName)
	if strings.HasSuffix(assetName, ".zip") {
		return extractUpdateExecutableZip(archivePath, destination, memberName)
	}
	return extractUpdateExecutableTarGz(archivePath, destination, memberName)
}

func extractUpdateExecutableTarGz(archivePath, destination, memberName string) (string, error) {
	file, err := os.Open(archivePath)
	if err != nil {
		return "", errors.New("无法读取更新包，已取消安装")
	}
	defer file.Close()
	gzipReader, err := gzip.NewReader(file)
	if err != nil {
		return "", errors.New("更新包不是有效的压缩文件，已取消安装")
	}
	defer gzipReader.Close()
	reader := tar.NewReader(gzipReader)
	found := false
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", errors.New("更新包已损坏，已取消安装")
		}
		name := strings.TrimPrefix(header.Name, "./")
		if name != memberName {
			continue
		}
		if (header.Typeflag != tar.TypeReg && header.Typeflag != tar.TypeRegA) || header.Size <= 0 || header.Size > maxUpdateExecutableBytes {
			return "", errors.New("更新包中的程序格式异常，已取消安装")
		}
		if found {
			return "", errors.New("更新包中程序重复，已取消安装")
		}
		if err := writeUpdateExecutable(destination, reader); err != nil {
			return "", err
		}
		found = true
	}
	if !found {
		return "", errors.New("更新包中没有当前平台的程序，已取消安装")
	}
	return destination, nil
}

func extractUpdateExecutableZip(archivePath, destination, memberName string) (string, error) {
	archive, err := zip.OpenReader(archivePath)
	if err != nil {
		return "", errors.New("更新包不是有效的压缩文件，已取消安装")
	}
	defer archive.Close()
	found := false
	for _, entry := range archive.File {
		name := strings.TrimPrefix(entry.Name, "./")
		if name != memberName {
			continue
		}
		if found || entry.FileInfo().IsDir() || entry.Mode()&os.ModeSymlink != 0 || entry.UncompressedSize64 == 0 || entry.UncompressedSize64 > uint64(maxUpdateExecutableBytes) {
			return "", errors.New("更新包中的程序格式异常，已取消安装")
		}
		reader, err := entry.Open()
		if err != nil {
			return "", errors.New("更新包已损坏，已取消安装")
		}
		writeErr := writeUpdateExecutable(destination, reader)
		closeErr := reader.Close()
		if writeErr != nil {
			return "", writeErr
		}
		if closeErr != nil {
			return "", errors.New("更新包已损坏，已取消安装")
		}
		found = true
	}
	if !found {
		return "", errors.New("更新包中没有当前平台的程序，已取消安装")
	}
	return destination, nil
}

func writeUpdateExecutable(destination string, source io.Reader) error {
	file, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o755)
	if err != nil {
		return errors.New("无法写入新版本程序，已取消安装")
	}
	written, copyErr := io.Copy(file, io.LimitReader(source, maxUpdateExecutableBytes+1))
	closeErr := file.Close()
	if copyErr != nil || closeErr != nil {
		return errors.New("解压新版本程序失败，已取消安装")
	}
	if written <= 0 || written > maxUpdateExecutableBytes {
		return errors.New("新版本程序超过大小上限或为空，已取消安装")
	}
	if err := os.Chmod(destination, 0o755); err != nil {
		return errors.New("无法准备新版本程序，已取消安装")
	}
	return nil
}

type limitedOutput struct {
	buffer bytes.Buffer
	max    int
}

func (l *limitedOutput) Write(p []byte) (int, error) {
	if l.buffer.Len() < l.max {
		remaining := l.max - l.buffer.Len()
		if len(p) > remaining {
			_, _ = l.buffer.Write(p[:remaining])
		} else {
			_, _ = l.buffer.Write(p)
		}
	}
	return len(p), nil
}

func verifyUpdateExecutable(ctx context.Context, executable, expectedVersion string) error {
	verifyCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(verifyCtx, executable, "-version")
	configureChildProcess(cmd)
	var output limitedOutput
	output.max = 256
	cmd.Stdout = &output
	cmd.Stderr = &output
	err := cmd.Run()
	if verifyCtx.Err() == context.DeadlineExceeded {
		return errors.New("新版本自检超时，已取消替换")
	}
	if err != nil {
		return errors.New("新版本无法通过启动自检，已取消替换")
	}
	if strings.TrimSpace(output.buffer.String()) != strings.TrimSpace(expectedVersion) {
		return errors.New("新版本自检的版本号不一致，已取消替换")
	}
	return nil
}

func replaceUpdateExecutable(current, staged string) error {
	current, err := filepath.EvalSymlinks(current)
	if err != nil {
		return errors.New("找不到当前课藏程序，无法替换")
	}
	if runtime.GOOS == "windows" {
		backup := current + ".old-" + fmt.Sprint(time.Now().UnixNano())
		if err := os.Rename(current, backup); err != nil {
			return errors.New("无法替换正在运行的课藏，请确认程序所在文件夹可写且没有其他程序占用")
		}
		if err := os.Rename(staged, current); err != nil {
			if rollbackErr := os.Rename(backup, current); rollbackErr != nil {
				return fmt.Errorf("写入新版本失败，且旧程序未能自动恢复（旧程序保存在 %s）", backup)
			}
			return errors.New("写入新版本失败，已恢复旧程序")
		}
		return nil
	}
	if err := os.Rename(staged, current); err != nil {
		return errors.New("无法写入新版本，旧程序保持不变")
	}
	return nil
}
