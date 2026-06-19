package main

import (
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
	"io"
)

const (
	AT_PORT     = "/dev/smd8"
	SERVER_IP   = "104.199.145.69"
	SERVER_PORT = "10196"
	IMEI        = "866308069131662"
	VEHICLE     = "KA1234"
	FIRMWARE    = "V1.0.2"
	CONTEXT_ID  = "1"
	CONN_ID     = "0"
)

type GNSSData struct {
	LatVal     string
	LatDir     string
	LonVal     string
	LonDir     string
	Altitude   string
	FixMode    string
	Satellites string
	Time       string
	Speed      string
	Heading    string
}

func sendATCmd(port *os.File, cmd string, waitMs int) string {
	port.Write([]byte(cmd + "\r"))
	time.Sleep(time.Duration(waitMs) * time.Millisecond)

	buf := make([]byte, 4096)
	port.SetReadDeadline(time.Now().Add(time.Duration(waitMs+500) * time.Millisecond))
	n, _ := port.Read(buf)
	return string(buf[:n])
}

func openPort() (*os.File, error) {
	return os.OpenFile(AT_PORT, os.O_RDWR, 0666)
}

func readGNSS() (*GNSSData, error) {
	port, err := openPort()
	if err != nil {
		return nil, fmt.Errorf("open port: %w", err)
	}
	defer port.Close()

	resp := sendATCmd(port, "AT+QGPSLOC=0", 2000)
	fmt.Printf("[DEBUG] QGPSLOC: %s\n", resp)

	if strings.Contains(resp, "CME ERROR") || strings.Contains(resp, "ERROR") {
		return nil, fmt.Errorf("GNSS error: %s", resp)
	}

	var raw string
	for _, line := range strings.Split(resp, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "+QGPSLOC:") {
			raw = strings.TrimSpace(strings.TrimPrefix(line, "+QGPSLOC:"))
			raw = strings.TrimSpace(strings.TrimPrefix(raw, " "))
			break
		}
	}
	if raw == "" {
		return nil, fmt.Errorf("no QGPSLOC data")
	}

	fields := strings.Split(raw, ",")
	if len(fields) < 11 {
		return nil, fmt.Errorf("incomplete fields: %s", raw)
	}

	g := &GNSSData{}

	utc := fields[0]
	if len(utc) >= 6 {
		g.Time = utc[:6]
	}
	date := fields[9]
	if len(date) == 6 {
		g.Time = date[0:2] + date[2:4] + "20" + date[4:6] + "," + g.Time
	}

	latFull := fields[1]
	if len(latFull) > 1 {
		g.LatDir = string(latFull[len(latFull)-1])
		g.LatVal = latFull[:len(latFull)-1]
	}

	lonFull := fields[2]
	if len(lonFull) > 1 {
		g.LonDir = string(lonFull[len(lonFull)-1])
		g.LonVal = lonFull[:len(lonFull)-1]
	}

	g.Altitude   = fields[4]
	g.FixMode    = fields[5]
	g.Heading    = fields[6]
	g.Speed      = fields[7]
	g.Satellites = fields[10]

	var speedKnots float64
	fmt.Sscanf(g.Speed, "%f", &speedKnots)
	g.Speed = fmt.Sprintf("%.2f", speedKnots*1.852)

	if g.Speed == ""      { g.Speed = "0.00" }
	if g.Heading == ""    { g.Heading = "0.00" }
	if g.Satellites == "" { g.Satellites = "0" }

	return g, nil
}

func xorChecksum(s string) string {
	var cs byte
	for _, b := range []byte(s) {
		cs ^= b
	}
	return fmt.Sprintf("%02X", cs)
}

func buildPacket(g *GNSSData) string {
	body := fmt.Sprintf(
		"$,LA5,ITPL,%s,NR,01,L,%s,%s,1,%s,%s,1,%s,%s,%s,%s,%s,%s,%s,2.99,2.84,airtel,1,1,12.9,3.8,0,17,404,10,0895,0E19230C,09854303,0895,0,0985432A,0895,0,0E8FEA15,0895,0,0,0,0,1100,10,001464,72,",
		FIRMWARE, IMEI, VEHICLE,
		g.Time, g.LatVal, g.LatDir, g.LonVal, g.LonDir,
		g.Speed, g.Heading, g.Satellites, g.Altitude,
	)
	cs := xorChecksum(body)
	return body + "*" + cs + "\r\n"
}

func sendViaAT(packet string) error {
	port, err := openPort()
	if err != nil {
		return fmt.Errorf("open port: %w", err)
	}
	defer port.Close()

	// Close any existing connection
	sendATCmd(port, "AT+QICLOSE="+CONN_ID, 1000)
	time.Sleep(500 * time.Millisecond)

	// Activate PDP context if needed
	resp := sendATCmd(port, "AT+QIACT?", 1000)
	if !strings.Contains(resp, CONTEXT_ID) {
		sendATCmd(port, fmt.Sprintf("AT+QICSGP=%s,1,\"airteliot.com\",\"\",\"\",1", CONTEXT_ID), 1000)
		sendATCmd(port, "AT+QIACT="+CONTEXT_ID, 5000)
	}

	// Open TCP connection
	openCmd := fmt.Sprintf("AT+QIOPEN=%s,%s,\"TCP\",\"%s\",%s,0,1",
		CONTEXT_ID, CONN_ID, SERVER_IP, SERVER_PORT)
	resp = sendATCmd(port, openCmd, 10000)
	fmt.Printf("[DEBUG] QIOPEN: %s\n", resp)

	// Wait for connect confirmation
	time.Sleep(2 * time.Second)
	buf := make([]byte, 256)
	port.SetReadDeadline(time.Now().Add(3 * time.Second))
	n, _ := port.Read(buf)
	connectResp := string(buf[:n])
	fmt.Printf("[DEBUG] Connect resp: %s\n", connectResp)

	if strings.Contains(connectResp, "ERROR") || strings.Contains(resp, "ERROR") {
		return fmt.Errorf("TCP open failed: %s %s", resp, connectResp)
	}

	// Send data
	sendCmd := fmt.Sprintf("AT+QISEND=%s,%d", CONN_ID, len(packet))
	port.Write([]byte(sendCmd + "\r"))
	time.Sleep(500 * time.Millisecond)

	// Wait for > prompt
	buf = make([]byte, 64)
	port.SetReadDeadline(time.Now().Add(2 * time.Second))
	n, _ = port.Read(buf)
	prompt := string(buf[:n])
	fmt.Printf("[DEBUG] Prompt: %q\n", prompt)

	if !strings.Contains(prompt, ">") {
		return fmt.Errorf("no send prompt, got: %s", prompt)
	}

	// Write packet data
	_, err = io.WriteString(port, packet)
	if err != nil {
		return fmt.Errorf("write packet: %w", err)
	}

	time.Sleep(1 * time.Second)
	buf = make([]byte, 256)
	port.SetReadDeadline(time.Now().Add(3 * time.Second))
	n, _ = port.Read(buf)
	sendResp := string(buf[:n])
	fmt.Printf("[DEBUG] Send resp: %s\n", sendResp)

	// Close connection
	sendATCmd(port, "AT+QICLOSE="+CONN_ID, 2000)

	if strings.Contains(sendResp, "SEND OK") || strings.Contains(sendResp, "OK") {
		return nil
	}
	return fmt.Errorf("send failed: %s", sendResp)
}

func main() {
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)

	fmt.Printf("EC25 GNSS Sender (AT-TCP mode) — server: %s:%s, IMEI: %s\n",
		SERVER_IP, SERVER_PORT, IMEI)

	for {
		select {
		case <-sig:
			fmt.Println("\nExiting.")
			os.Exit(0)
		default:
		}

		fmt.Println("Reading GNSS...")
		g, err := readGNSS()
		if err != nil {
			fmt.Printf("GNSS error: %v — retry in 5s\n", err)
			time.Sleep(5 * time.Second)
			continue
		}

		fmt.Printf("LAT:%s%s LON:%s%s ALT:%s SPD:%s HDG:%s SAT:%s TIME:%s\n",
			g.LatVal, g.LatDir, g.LonVal, g.LonDir,
			g.Altitude, g.Speed, g.Heading, g.Satellites, g.Time)

		packet := buildPacket(g)
		fmt.Printf("Packet: %s", packet)

		fmt.Println("Sending via AT TCP...")
		if err := sendViaAT(packet); err != nil {
			fmt.Printf("Send error: %v — retry in 5s\n", err)
			time.Sleep(5 * time.Second)
			continue
		}

		fmt.Println("Sent successfully!")
		time.Sleep(10 * time.Second)
	}
}