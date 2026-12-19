package main

import (
	"context"
	"log"
	"net"
	"strings"

	"golang.org/x/net/dns/dnsmessage"
)

var mdnsAddr = &net.UDPAddr{
	IP:   net.IPv4(224, 0, 0, 251),
	Port: 5353,
}

// startMDNS starts a minimal pure-Go mDNS responder for "<host>.local.".
// If binding UDP 5353 fails (e.g., in restricted networks), it logs a warning and returns.
func startMDNS(ctx context.Context, host string) {
	host = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".local")
	if host == "" {
		return
	}
	fqdn := host + ".local."

	conn, err := net.ListenMulticastUDP("udp4", nil, mdnsAddr)
	if err != nil {
		log.Printf("[mdns] disabled (cannot bind 224.0.0.251:5353): %v", err)
		return
	}

	log.Printf("[mdns] responding for %s -> %v", strings.TrimSuffix(fqdn, "."), getLocalIPv4s())

	go func() {
		<-ctx.Done()
		_ = conn.Close()
	}()

	go func() {
		buf := make([]byte, 4096)
		for {
			n, src, err := conn.ReadFromUDP(buf)
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				continue
			}

			var msg dnsmessage.Message
			if err := msg.Unpack(buf[:n]); err != nil {
				continue
			}
			if msg.Header.Response || len(msg.Questions) == 0 {
				continue
			}

			var matchedQuestions []dnsmessage.Question
			for _, q := range msg.Questions {
				qName := strings.ToLower(q.Name.String())
				if qName == fqdn && (q.Type == dnsmessage.TypeA || q.Type == dnsmessage.TypeALL) {
					matchedQuestions = append(matchedQuestions, q)
				}
			}
			if len(matchedQuestions) == 0 {
				continue
			}

			ips := getLocalIPv4s()
			if len(ips) == 0 {
				continue
			}

			respBytes, err := buildMDNSResponse(msg.Header.ID, matchedQuestions[0].Name, ips)
			if err != nil {
				continue
			}

			// Multicast response per RFC 6762, or unicast if QU bit (0x8000) is set.
			if matchedQuestions[0].Class&0x8000 != 0 && src != nil {
				_, _ = conn.WriteToUDP(respBytes, src)
			} else {
				_, _ = conn.WriteToUDP(respBytes, mdnsAddr)
			}
		}
	}()
}

func buildMDNSResponse(id uint16, name dnsmessage.Name, ipStrs []string) ([]byte, error) {
	answers := make([]dnsmessage.Resource, 0, len(ipStrs))
	for _, s := range ipStrs {
		ip := net.ParseIP(s).To4()
		if ip == nil {
			continue
		}
		var a [4]byte
		copy(a[:], ip)
		answers = append(answers, dnsmessage.Resource{
			Header: dnsmessage.ResourceHeader{
				Name:  name,
				Type:  dnsmessage.TypeA,
				Class: dnsmessage.ClassINET | 0x8000, // Cache-flush bit per RFC 6762
				TTL:   120,
			},
			Body: &dnsmessage.AResource{A: a},
		})
	}

	resp := dnsmessage.Message{
		Header: dnsmessage.Header{
			ID:            id,
			Response:      true,
			Authoritative: true,
		},
		Answers: answers,
	}
	return resp.Pack()
}

func getLocalIPv4s() []string {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var ips []string
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		// Skip common virtual/docker bridge interfaces (e.g. docker0, veth*, br-<12-hex>),
		// while preserving OpenWrt's br-lan.
		lower := strings.ToLower(iface.Name)
		if strings.HasPrefix(lower, "docker") || strings.HasPrefix(lower, "veth") || (strings.HasPrefix(lower, "br-") && len(lower) == 15) {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			ipNet, ok := addr.(*net.IPNet)
			if !ok || ipNet.IP == nil {
				continue
			}
			v4 := ipNet.IP.To4()
			if v4 == nil || v4.IsLoopback() || v4.IsLinkLocalUnicast() {
				continue
			}
			ips = append(ips, v4.String())
		}
	}
	return ips
}
