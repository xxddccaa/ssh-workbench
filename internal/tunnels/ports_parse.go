package tunnels

import (
	"net"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// ListeningPort describes a TCP listening socket discovered on a remote host.
type ListeningPort struct {
	Port      int      `json:"port"`
	BindAddr  string   `json:"bindAddr"`
	Process   string   `json:"process,omitempty"`
	LocalOnly bool     `json:"localOnly"`
	ForwardID string   `json:"forwardId,omitempty"`
	LocalPort int      `json:"localPort,omitempty"`
	bindAddrs []string
}

func (p ListeningPort) observedBindAddrs() []string {
	if len(p.bindAddrs) > 0 {
		out := make([]string, 0, len(p.bindAddrs))
		for _, addr := range p.bindAddrs {
			out = appendUniqueBindAddr(out, addr)
		}
		return out
	}
	if normalized := normalizeBindAddr(p.BindAddr); normalized != "" {
		return []string{normalized}
	}
	return nil
}

var processNamePattern = regexp.MustCompile(`\(\("([^"]+)"`)

// ParsePortDiscovery parses the output produced by the read-only discovery
// script run over SSH exec (ss, /proc/net/tcp{,6}, or lsof).
func ParsePortDiscovery(output string) ([]ListeningPort, bool) {
	trimmed := strings.TrimSpace(output)
	if trimmed == "" {
		return []ListeningPort{}, true
	}
	if strings.Contains(trimmed, "__UNSUPPORTED__") {
		return nil, false
	}
	var ports []ListeningPort
	switch {
	case strings.Contains(trimmed, "__PROC_TCP__"):
		ports = parseProcTCPCombined(trimmed)
	case strings.Contains(trimmed, "__LSOF__"):
		ports = ParseLsofOutput(strings.TrimPrefix(trimmed, "__LSOF__"))
	default:
		ports = ParseSSOutput(trimmed)
	}
	return normalizePorts(ports), true
}

// ParseSSOutput parses output from `ss -tlnpH` or `ss -tlnH`.
func ParseSSOutput(output string) []ListeningPort {
	var result []ListeningPort
	for _, line := range strings.Split(output, "\n") {
		fields := strings.Fields(strings.TrimSpace(line))
		if len(fields) < 4 {
			continue
		}
		if fields[0] != "LISTEN" {
			continue
		}
		localAddr := fields[3]
		host, port, ok := splitListenEndpoint(localAddr)
		if !ok {
			continue
		}
		process := ""
		if match := processNamePattern.FindStringSubmatch(line); len(match) == 2 {
			process = match[1]
		}
		result = append(result, ListeningPort{
			Port:      port,
			BindAddr:  host,
			Process:   process,
			LocalOnly: isLoopbackBind(host),
		})
	}
	return result
}

func parseProcTCPCombined(output string) []ListeningPort {
	var result []ListeningPort
	isV6 := false
	for _, line := range strings.Split(output, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "__PROC_TCP__" {
			isV6 = false
			continue
		}
		if trimmed == "__PROC_TCP6__" {
			isV6 = true
			continue
		}
		if entry, ok := parseProcTCPLine(trimmed, isV6); ok {
			result = append(result, entry)
		}
	}
	return result
}

// ParseProcNetTCP parses /proc/net/tcp or /proc/net/tcp6 content.
func ParseProcNetTCP(output string, ipv6 bool) []ListeningPort {
	var result []ListeningPort
	for _, line := range strings.Split(output, "\n") {
		if entry, ok := parseProcTCPLine(strings.TrimSpace(line), ipv6); ok {
			result = append(result, entry)
		}
	}
	return result
}

func parseProcTCPLine(line string, ipv6 bool) (ListeningPort, bool) {
	fields := strings.Fields(line)
	if len(fields) < 4 || fields[0] == "sl" {
		return ListeningPort{}, false
	}
	// TCP_LISTEN state is 0A in /proc/net/tcp.
	if fields[3] != "0A" {
		return ListeningPort{}, false
	}
	addrParts := strings.Split(fields[1], ":")
	if len(addrParts) != 2 {
		return ListeningPort{}, false
	}
	portValue, err := strconv.ParseUint(addrParts[1], 16, 16)
	if err != nil || portValue == 0 {
		return ListeningPort{}, false
	}
	host := decodeProcIP(addrParts[0], ipv6)
	return ListeningPort{
		Port:      int(portValue),
		BindAddr:  host,
		LocalOnly: isLoopbackBind(host),
	}, true
}

func decodeProcIP(hexAddr string, ipv6 bool) string {
	if !ipv6 && len(hexAddr) == 8 {
		value, err := strconv.ParseUint(hexAddr, 16, 32)
		if err != nil {
			return hexAddr
		}
		ip := net.IPv4(byte(value), byte(value>>8), byte(value>>16), byte(value>>24))
		return ip.String()
	}
	if ipv6 && len(hexAddr) == 32 {
		raw := make([]byte, 16)
		for word := 0; word < 4; word++ {
			chunk, err := strconv.ParseUint(hexAddr[word*8:(word+1)*8], 16, 32)
			if err != nil {
				return hexAddr
			}
			raw[word*4] = byte(chunk)
			raw[word*4+1] = byte(chunk >> 8)
			raw[word*4+2] = byte(chunk >> 16)
			raw[word*4+3] = byte(chunk >> 24)
		}
		return net.IP(raw).String()
	}
	return hexAddr
}

// ParseLsofOutput parses `lsof -nP -iTCP -sTCP:LISTEN` output (macOS/BSD).
func ParseLsofOutput(output string) []ListeningPort {
	var result []ListeningPort
	for _, line := range strings.Split(output, "\n") {
		fields := strings.Fields(strings.TrimSpace(line))
		if len(fields) < 9 || fields[0] == "COMMAND" {
			continue
		}
		nameField := fields[8]
		host, port, ok := splitListenEndpoint(nameField)
		if !ok {
			continue
		}
		result = append(result, ListeningPort{
			Port:      port,
			BindAddr:  host,
			Process:   fields[0],
			LocalOnly: isLoopbackBind(host),
		})
	}
	return result
}

func splitListenEndpoint(raw string) (string, int, bool) {
	// Strip Linux interface scopes like "127.0.0.53%lo:53".
	idx := strings.LastIndexByte(raw, ':')
	if idx <= 0 || idx == len(raw)-1 {
		return "", 0, false
	}
	host := raw[:idx]
	portText := raw[idx+1:]
	portValue, err := strconv.ParseUint(portText, 10, 16)
	if err != nil || portValue == 0 {
		return "", 0, false
	}
	host = strings.Trim(host, "[]")
	if zone := strings.IndexByte(host, '%'); zone >= 0 {
		host = host[:zone]
	}
	return host, int(portValue), true
}

func normalizeBindAddr(bindAddr string) string {
	trimmed := strings.Trim(strings.TrimSpace(bindAddr), "[]")
	if zone := strings.IndexByte(trimmed, '%'); zone >= 0 {
		trimmed = trimmed[:zone]
	}
	return trimmed
}

func appendUniqueBindAddr(addrs []string, addr string) []string {
	normalized := normalizeBindAddr(addr)
	if normalized == "" {
		return addrs
	}
	for _, existing := range addrs {
		if existing == normalized {
			return addrs
		}
	}
	return append(addrs, normalized)
}

func isIPv6BindAddr(bindAddr string) bool {
	ip := net.ParseIP(normalizeBindAddr(bindAddr))
	return ip != nil && ip.To4() == nil
}

func isExplicitIPv4BindAddr(bindAddr string) bool {
	switch normalizeBindAddr(bindAddr) {
	case "127.0.0.1", "0.0.0.0":
		return true
	default:
		return false
	}
}

func isLoopbackBind(host string) bool {
	normalized := normalizeBindAddr(host)
	if normalized == "localhost" {
		return true
	}
	ip := net.ParseIP(normalized)
	return ip != nil && ip.IsLoopback()
}

func bindAddrPriority(addr string) (scopeRank int, familyRank int, value string) {
	normalized := normalizeBindAddr(addr)
	if normalized == "" {
		return 2, 0, ""
	}
	if isLoopbackBind(normalized) {
		scopeRank = 1
	}
	ip := net.ParseIP(normalized)
	switch {
	case ip != nil && ip.To4() != nil:
		familyRank = 0
	case ip == nil:
		familyRank = 1
	default:
		familyRank = 2
	}
	return scopeRank, familyRank, normalized
}

func preferBindAddr(candidate, current string) bool {
	cs, cf, cv := bindAddrPriority(candidate)
	os, of, ov := bindAddrPriority(current)
	if cs != os {
		return cs < os
	}
	if cf != of {
		return cf < of
	}
	return cv < ov
}

func normalizePorts(raw []ListeningPort) []ListeningPort {
	byPort := make(map[int]ListeningPort, len(raw))
	for _, entry := range raw {
		if entry.Port < 1 || entry.Port > 65535 {
			continue
		}
		entry.BindAddr = normalizeBindAddr(entry.BindAddr)
		addrs := entry.observedBindAddrs()
		existing, exists := byPort[entry.Port]
		if !exists {
			entry.bindAddrs = addrs
			byPort[entry.Port] = entry
			continue
		}
		if existing.Process == "" && entry.Process != "" {
			existing.Process = entry.Process
		}
		for _, addr := range addrs {
			existing.bindAddrs = appendUniqueBindAddr(existing.bindAddrs, addr)
		}
		existing.LocalOnly = existing.LocalOnly && entry.LocalOnly
		if preferBindAddr(entry.BindAddr, existing.BindAddr) {
			existing.BindAddr = entry.BindAddr
		}
		byPort[entry.Port] = existing
	}
	ports := make([]ListeningPort, 0, len(byPort))
	for _, entry := range byPort {
		if len(entry.bindAddrs) > 1 {
			sort.Strings(entry.bindAddrs)
		}
		if len(entry.bindAddrs) > 0 {
			best := entry.bindAddrs[0]
			for _, addr := range entry.bindAddrs[1:] {
				if preferBindAddr(addr, best) {
					best = addr
				}
			}
			entry.BindAddr = best
		}
		ports = append(ports, entry)
	}
	sort.Slice(ports, func(i, j int) bool { return ports[i].Port < ports[j].Port })
	return ports
}
