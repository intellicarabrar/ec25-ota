package main

import (
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

const (
	atPort        = "/dev/smd8"
	apn           = "airteliot.com"
	serverHost    = "ec25-ota.pages.dev"
	appName       = "gnss_sender"
	binaryPath    = "/usrdata/gnss_sender"
	backupPath    = "/usrdata/gnss_sender.bak"
	tempPath      = "/usrdata/gnss_sender.new"
	versionFile   = "/usrdata/current_version.txt"
	checkInterval = 1 * time.Minute
	crashWindow   = 30 * time.Second
)

var (
	process  *exec.Cmd
	updating bool
)

func versionURL() string {
	return fmt.Sprintf("https://%s/version.txt", serverHost)
}

func downloadURL() string {
	return fmt.Sprintf("https://%s/gnss_sender", serverHost)
}

// ── AT helpers ────────────────────────────────────────────────

func openAT() (*os.File, error) {
	return os.OpenFile(atPort, os.O_RDWR, 0666)
}

func drainPort(port *os.File) {
	buf := make([]byte, 1024)
	for {
		port.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
		n, _ := port.Read(buf)
		if n == 0 {
			break
		}
	}
}

func readUntil(port *os.File, timeout time.Duration, terms ...string) string {
	var b strings.Builder
	buf := make([]byte, 4096)
	dl := time.Now().Add(timeout)
	for time.Now().Before(dl) {
		port.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
		n, _ := port.Read(buf)
		if n > 0 {
			b.Write(buf[:n])
			s := b.String()
			for _, t := range terms {
				if strings.Contains(s, t) {
					return s
				}
			}
		}
	}
	return b.String()
}

func sendAT(port *os.File, cmd string, timeout time.Duration, terms ...string) string {
	port.Write([]byte(cmd + "\r"))
	if len(terms) == 0 {
		terms = []string{"OK", "ERROR"}
	}
	return readUntil(port, timeout, terms...)
}

// ── QHTTP helpers ─────────────────────────────────────────────

func httpSetup(port *os.File) {
	drainPort(port)

	r := sendAT(port, "AT+QIACT?", 3*time.Second)
	if !strings.Contains(r, "1") {
		sendAT(port, fmt.Sprintf(`AT+QICSGP=1,1,"%s","","",1`, apn), 3*time.Second)
		sendAT(port, "AT+QIACT=1", 10*time.Second)
	}

	sendAT(port, `AT+QHTTPCFG="contextid",1`, 5*time.Second)
	sendAT(port, `AT+QHTTPCFG="responseheader",0`, 3*time.Second)
	sendAT(port, `AT+QHTTPCFG="sslctxid",1`, 3*time.Second)
	sendAT(port, `AT+QSSLCFG="sslversion",1,4`, 3*time.Second)
	sendAT(port, `AT+QSSLCFG="ciphersuite",1,0xFFFF`, 3*time.Second)
	sendAT(port, `AT+QSSLCFG="seclevel",1,0`, 3*time.Second)
}

func httpSetURL(port *os.File, url string) error {
	port.Write([]byte(fmt.Sprintf("AT+QHTTPURL=%d,5\r", len(url))))
	r := readUntil(port, 10*time.Second, "CONNECT", "ERROR")
	if !strings.Contains(r, "CONNECT") {
		return fmt.Errorf("QHTTPURL: %s", strings.TrimSpace(r))
	}
	port.Write([]byte(url))
	r = readUntil(port, 10*time.Second, "OK", "ERROR")
	if !strings.Contains(r, "OK") {
		return fmt.Errorf("URL send: %s", strings.TrimSpace(r))
	}
	return nil
}

func parseLen(r string) int {
	for _, line := range strings.Split(r, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "+QHTTPGET:") {
			parts := strings.Split(line, ",")
			if len(parts) >= 3 {
				var n int
				fmt.Sscanf(strings.TrimSpace(parts[2]), "%d", &n)
				return n
			}
		}
	}
	return 0
}

func waitConnect(port *os.File) ([]byte, error) {
	var acc string
	buf := make([]byte, 256)
	dl := time.Now().Add(10 * time.Second)
	for time.Now().Before(dl) {
		port.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
		n, _ := port.Read(buf)
		if n > 0 {
			acc += string(buf[:n])
			if idx := strings.Index(acc, "CONNECT\r\n"); idx >= 0 {
				return []byte(acc[idx+len("CONNECT\r\n"):]), nil
			}
		}
	}
	return nil, fmt.Errorf("no CONNECT in response")
}

func readExact(port *os.File, dest *os.File, total int, pre []byte) error {
	written := 0
	if len(pre) > 0 {
		n, _ := dest.Write(pre)
		written += n
	}
	buf := make([]byte, 8192)
	dl := time.Now().Add(120 * time.Second)
	for written < total && time.Now().Before(dl) {
		need := total - written
		if need > len(buf) {
			need = len(buf)
		}
		port.SetReadDeadline(time.Now().Add(2 * time.Second))
		n, _ := port.Read(buf[:need])
		if n > 0 {
			dest.Write(buf[:n])
			written += n
		}
	}
	if written < total {
		return fmt.Errorf("incomplete: got %d, want %d bytes", written, total)
	}
	return nil
}

// ── Public HTTP functions ─────────────────────────────────────

func httpGetString(url string) (string, error) {
	port, err := openAT()
	if err != nil {
		return "", err
	}
	defer port.Close()

	httpSetup(port)
	if err := httpSetURL(port, url); err != nil {
		return "", err
	}

	r := sendAT(port, "AT+QHTTPGET=30", 35*time.Second, "+QHTTPGET:", "ERROR")
	fmt.Printf("[updater] QHTTPGET: %s\n", strings.TrimSpace(r))
	n := parseLen(r)
	if n == 0 {
		return "", fmt.Errorf("no content-length: %s", strings.TrimSpace(r))
	}

	port.Write([]byte("AT+QHTTPREAD=30\r"))
	pre, err := waitConnect(port)
	if err != nil {
		return "", err
	}

	body := append([]byte{}, pre...)
	buf := make([]byte, 1024)
	dl := time.Now().Add(30 * time.Second)
	for len(body) < n && time.Now().Before(dl) {
		need := n - len(body)
		if need > len(buf) {
			need = len(buf)
		}
		port.SetReadDeadline(time.Now().Add(time.Second))
		cnt, _ := port.Read(buf[:need])
		if cnt > 0 {
			body = append(body, buf[:cnt]...)
		}
	}
	end := n
	if len(body) < end {
		end = len(body)
	}
	return strings.TrimSpace(string(body[:end])), nil
}

func httpGetFile(url, dest string) error {
	port, err := openAT()
	if err != nil {
		return err
	}
	defer port.Close()

	httpSetup(port)
	if err := httpSetURL(port, url); err != nil {
		return err
	}

	r := sendAT(port, "AT+QHTTPGET=120", 125*time.Second, "+QHTTPGET:", "ERROR")
	fmt.Printf("[updater] QHTTPGET: %s\n", strings.TrimSpace(r))
	n := parseLen(r)
	if n == 0 {
		return fmt.Errorf("no content-length: %s", strings.TrimSpace(r))
	}

	port.Write([]byte("AT+QHTTPREAD=120\r"))
	pre, err := waitConnect(port)
	if err != nil {
		return err
	}

	f, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0755)
	if err != nil {
		return err
	}
	defer f.Close()

	return readExact(port, f, n, pre)
}

// ── SHA256 ────────────────────────────────────────────────────

func sha256File(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", h.Sum(nil)), nil
}

// ── Process management ────────────────────────────────────────

func startProcess() {
	process = exec.Command(binaryPath)
	process.Stdout = os.Stdout
	process.Stderr = os.Stderr
	if err := process.Start(); err != nil {
		fmt.Printf("[updater] start failed: %v\n", err)
		process = nil
		return
	}
	fmt.Printf("[updater] gnss_sender started (PID %d)\n", process.Process.Pid)
	go func() {
		err := process.Wait()
		if !updating {
			fmt.Printf("[updater] gnss_sender exited: %v — restarting in 5s\n", err)
			time.Sleep(5 * time.Second)
			startProcess()
		}
	}()
}

func stopProcess() {
	if process == nil || process.Process == nil {
		return
	}
	fmt.Printf("[updater] stopping PID %d\n", process.Process.Pid)
	process.Process.Signal(syscall.SIGTERM)
	time.Sleep(2 * time.Second)
	process.Process.Kill()
	time.Sleep(500 * time.Millisecond)
	process = nil
}

// ── Version helpers ───────────────────────────────────────────

func localVersion() string {
	b, _ := os.ReadFile(versionFile)
	return strings.TrimSpace(string(b))
}

func saveVersion(v string) {
	os.WriteFile(versionFile, []byte(v), 0644)
}

// ── OTA update ────────────────────────────────────────────────

func checkAndUpdate() {
	updating = true
	stopProcess()
	time.Sleep(3 * time.Second)

	remote, err := httpGetString(versionURL())
	if err != nil {
		fmt.Printf("[updater] version check failed: %v\n", err)
		updating = false
		startProcess()
		return
	}
	local := localVersion()
	fmt.Printf("[updater] local=%q remote=%q\n", local, remote)

	if remote == local {
		updating = false
		startProcess()
		return
	}

	fmt.Println("[updater] update detected — downloading")

	if err := httpGetFile(downloadURL(), tempPath); err != nil {
		fmt.Printf("[updater] download failed: %v\n", err)
		os.Remove(tempPath)
		updating = false
		startProcess()
		return
	}

	f, err := os.Open(tempPath)
	if err != nil {
		fmt.Printf("[updater] cannot open download: %v\n", err)
		os.Remove(tempPath)
		updating = false
		startProcess()
		return
	}
	magic := make([]byte, 4)
	f.Read(magic)
	f.Close()
	if string(magic) != "\x7fELF" {
		fmt.Println("[updater] downloaded file is not a valid ELF binary")
		os.Remove(tempPath)
		updating = false
		startProcess()
		return
	}
	fmt.Println("[updater] binary verified (ELF OK)")

	sum, _ := sha256File(tempPath)
	fmt.Printf("[updater] SHA256: %s\n", sum)

	os.Remove(backupPath)
	os.Rename(binaryPath, backupPath)
	if err := os.Rename(tempPath, binaryPath); err != nil {
		fmt.Printf("[updater] rename failed: %v\n", err)
		os.Rename(backupPath, binaryPath)
		updating = false
		startProcess()
		return
	}
	saveVersion(remote)

	startedAt := time.Now()
	updating = false
	startProcess()
	time.Sleep(crashWindow)

	if process == nil {
		fmt.Println("[updater] new binary unstable — rolling back")
		os.Remove(binaryPath)
		os.Rename(backupPath, binaryPath)
		saveVersion(local)
		startProcess()
		return
	}
	fmt.Printf("[updater] update complete in %.0fs — now at %s\n",
		time.Since(startedAt).Seconds(), remote)
}

// ── Main ──────────────────────────────────────────────────────

func main() {
	fmt.Printf("[updater] starting — server %s\n", serverHost)
	if localVersion() == "" {
		saveVersion("unknown")
	}

	if _, err := os.Stat(binaryPath); os.IsNotExist(err) {
		if in, err := os.Open("/data/gnss_sender"); err == nil {
			if out, err := os.OpenFile(binaryPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0755); err == nil {
				io.Copy(out, in)
				out.Close()
			}
			in.Close()
			fmt.Println("[updater] copied gnss_sender to /usrdata/")
		}
	}

	startProcess()

	for range time.NewTicker(checkInterval).C {
		checkAndUpdate()
	}
}
