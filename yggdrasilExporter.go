package main

import (
	"fmt"
	"log"
	"net/http"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

var (
	getpeers = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "yggdrasil_peers_total",
		Help: "Total number of peer table rows from yggdrasilctl getPeers",
	})
	getrunnedpeers = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "yggdrasil_peers_up_total",
		Help: "Number of peers in Up state",
	})
	getsessions = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "yggdrasil_sessions_total",
		Help: "Total number of active sessions",
	})

	peerLabels = []string{"ip_address", "uri", "dir"}

	peerUp = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "yggdrasil_peer_up",
		Help: "Peer state (1 = Up, 0 = otherwise)",
	}, peerLabels)

	peerUptimeSeconds = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "yggdrasil_peer_uptime_seconds",
		Help: "Peer uptime in seconds",
	}, peerLabels)

	peerRTTMs = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "yggdrasil_peer_rtt_ms",
		Help: "Peer RTT in milliseconds",
	}, peerLabels)

	peerRXBytes = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "yggdrasil_peer_rx_bytes",
		Help: "Peer received bytes (RX)",
	}, peerLabels)

	peerTXBytes = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "yggdrasil_peer_tx_bytes",
		Help: "Peer transmitted bytes (TX)",
	}, peerLabels)

	peerDownRateBytesPerSec = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "yggdrasil_peer_down_bytes_per_second",
		Help: "Peer current download rate in bytes/sec (Down)",
	}, peerLabels)

	peerUpRateBytesPerSec = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "yggdrasil_peer_up_bytes_per_second",
		Help: "Peer current upload rate in bytes/sec (Up)",
	}, peerLabels)

	peerPriority = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "yggdrasil_peer_priority",
		Help: "Peer priority (Pr)",
	}, peerLabels)

	peerCost = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "yggdrasil_peer_cost",
		Help: "Peer path cost (Cost)",
	}, peerLabels)

	mu         sync.Mutex
	activeKeys = map[string][3]string{}
)

var sizeWithUnitRe = regexp.MustCompile(`^([0-9]+(?:\.[0-9]+)?)\s*([a-zA-Z]+)$`)

func parseByteSize(raw string) (float64, bool) {
	s := strings.TrimSpace(raw)
	if s == "" || s == "-" {
		return 0, false
	}
	// Убираем суффикс /s для скорости (например 2.8KB/s -> 2.8KB, 2B/s -> 2B)
	s = strings.TrimSuffix(s, "/s")
	s = strings.TrimSpace(s)

	m := sizeWithUnitRe.FindStringSubmatch(s)
	if m == nil {
		v, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return 0, false
		}
		return v, true
	}

	val, err := strconv.ParseFloat(m[1], 64)
	if err != nil {
		return 0, false
	}

	// В выводе yggdrasilctl обычно десятичные единицы (KB/MB/GB), но поддержим и KiB/MiB/GiB на всякий случай
	switch strings.ToLower(m[2]) {
	case "b":
		return val, true
	case "kb":
		return val * 1e3, true
	case "mb":
		return val * 1e6, true
	case "gb":
		return val * 1e9, true
	case "tb":
		return val * 1e12, true
	case "kib":
		return val * 1024, true
	case "mib":
		return val * 1024 * 1024, true
	case "gib":
		return val * 1024 * 1024 * 1024, true
	case "tib":
		return val * 1024 * 1024 * 1024 * 1024, true
	default:
		return 0, false
	}
}

func parseRTTMs(raw string) (float64, bool) {
	s := strings.TrimSpace(raw)
	if s == "" || s == "-" {
		return 0, false
	}
	s = strings.TrimSuffix(s, "ms")
	v, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil {
		return 0, false
	}
	return v, true
}

var durationTokenRe = regexp.MustCompile(`([0-9]+(?:\.[0-9]+)?)(h|m|s)`)

func parseUptimeSeconds(raw string) (float64, bool) {
	s := strings.TrimSpace(raw)
	if s == "" || s == "-" {
		return 0, false
	}
	if d, err := time.ParseDuration(s); err == nil {
		return d.Seconds(), true
	}
	matches := durationTokenRe.FindAllStringSubmatch(s, -1)
	if len(matches) == 0 {
		return 0, false
	}
	var total float64
	for _, m := range matches {
		val, err := strconv.ParseFloat(m[1], 64)
		if err != nil {
			return 0, false
		}
		switch m[2] {
		case "h":
			total += val * 3600
		case "m":
			total += val * 60
		case "s":
			total += val
		}
	}
	return total, true
}

func deletePeerSeries(lbls [3]string) {
	peerUp.DeleteLabelValues(lbls[0], lbls[1], lbls[2])
	peerUptimeSeconds.DeleteLabelValues(lbls[0], lbls[1], lbls[2])
	peerRTTMs.DeleteLabelValues(lbls[0], lbls[1], lbls[2])
	peerRXBytes.DeleteLabelValues(lbls[0], lbls[1], lbls[2])
	peerTXBytes.DeleteLabelValues(lbls[0], lbls[1], lbls[2])
	peerDownRateBytesPerSec.DeleteLabelValues(lbls[0], lbls[1], lbls[2])
	peerUpRateBytesPerSec.DeleteLabelValues(lbls[0], lbls[1], lbls[2])
	peerPriority.DeleteLabelValues(lbls[0], lbls[1], lbls[2])
	peerCost.DeleteLabelValues(lbls[0], lbls[1], lbls[2])
}

func collectPeers() {
	out, err := exec.Command("yggdrasilctl", "getPeers").Output()
	if err != nil {
		log.Printf("Error executing 'yggdrasilctl getPeers': %v\n", err)
		return
	}

	lines := strings.Split(string(out), "\n")
	seen := map[string][3]string{}
	var totalRows, upRows int

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "│") || !strings.HasSuffix(trimmed, "│") {
			continue
		}

		rawCols := strings.Split(trimmed, "│")
		// У строки с N колонками при split по '│' будет N+2 элементов (пустые до первой и после последней '│')
		if len(rawCols) < 14 {
			continue
		}

		cols := make([]string, len(rawCols)-2)
		for i := 1; i < len(rawCols)-1; i++ {
			cols[i-1] = strings.TrimSpace(rawCols[i])
		}

		// Пропускаем строку заголовка таблицы
		if cols[0] == "URI" && cols[1] == "State" {
			continue
		}

		uri := cols[0]
		state := cols[1]
		dir := cols[2]
		ipAddr := cols[3]
		uptimeStr := cols[4]
		rttStr := cols[5]
		rxStr := cols[6]
		txStr := cols[7]
		downStr := cols[8]
		upStr := cols[9]
		prStr := cols[10]
		costStr := cols[11]

		totalRows++
		isUp := state == "Up"
		if isUp {
			upRows++
		}

		key := ipAddr + "|" + uri + "|" + dir
		lbls := [3]string{ipAddr, uri, dir}
		seen[key] = lbls

		if isUp {
			peerUp.WithLabelValues(ipAddr, uri, dir).Set(1)
		} else {
			peerUp.WithLabelValues(ipAddr, uri, dir).Set(0)
		}

		if sec, ok := parseUptimeSeconds(uptimeStr); ok {
			peerUptimeSeconds.WithLabelValues(ipAddr, uri, dir).Set(sec)
		}
		if rtt, ok := parseRTTMs(rttStr); ok {
			peerRTTMs.WithLabelValues(ipAddr, uri, dir).Set(rtt)
		}
		if rx, ok := parseByteSize(rxStr); ok {
			peerRXBytes.WithLabelValues(ipAddr, uri, dir).Set(rx)
		}
		if tx, ok := parseByteSize(txStr); ok {
			peerTXBytes.WithLabelValues(ipAddr, uri, dir).Set(tx)
		}
		if downRate, ok := parseByteSize(downStr); ok {
			peerDownRateBytesPerSec.WithLabelValues(ipAddr, uri, dir).Set(downRate)
		} else {
			peerDownRateBytesPerSec.WithLabelValues(ipAddr, uri, dir).Set(0)
		}
		if upRate, ok := parseByteSize(upStr); ok {
			peerUpRateBytesPerSec.WithLabelValues(ipAddr, uri, dir).Set(upRate)
		} else {
			peerUpRateBytesPerSec.WithLabelValues(ipAddr, uri, dir).Set(0)
		}
		if pr, err := strconv.ParseFloat(prStr, 64); err == nil {
			peerPriority.WithLabelValues(ipAddr, uri, dir).Set(pr)
		}
		if cost, err := strconv.ParseFloat(costStr, 64); err == nil {
			peerCost.WithLabelValues(ipAddr, uri, dir).Set(cost)
		}
	}

	mu.Lock()
	for k, oldLbls := range activeKeys {
		if _, exists := seen[k]; !exists {
			deletePeerSeries(oldLbls)
		}
	}
	activeKeys = seen
	mu.Unlock()

	getpeers.Set(float64(totalRows))
	getrunnedpeers.Set(float64(upRows))
}

func collectSessionsCount() {
	out, err := exec.Command("bash", "-c", "yggdrasilctl getsessions | tail -n +2 | wc -l").Output()
	if err != nil {
		log.Printf("Error executing getsessions count: %v\n", err)
		return
	}
	val, err := strconv.ParseFloat(strings.TrimSpace(string(out)), 64)
	if err != nil {
		log.Printf("Error parsing sessions count '%s': %v\n", string(out), err)
		return
	}
	getsessions.Set(val)
}

func main() {
	prometheus.MustRegister(
		getpeers,
		getrunnedpeers,
		getsessions,
		peerUp,
		peerUptimeSeconds,
		peerRTTMs,
		peerRXBytes,
		peerTXBytes,
		peerDownRateBytesPerSec,
		peerUpRateBytesPerSec,
		peerPriority,
		peerCost,
	)

	go func() {
		for {
			collectPeers()
			collectSessionsCount()
			time.Sleep(60 * time.Second)
		}
	}()

	http.Handle("/metrics", promhttp.Handler())

	fmt.Println("Starting exporter on :9120")
	log.Fatal(http.ListenAndServe(":9120", nil))
}
