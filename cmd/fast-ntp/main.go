package main

import (
	"encoding/binary"
	"flag"
	"fmt"
	"net"
	"os"
	"sync"
	"time"
)

const ntpEpochOffset = 2208988800 // seconds from 1900-01-01 to 1970-01-01

func queryNTP(addr string, timeout time.Duration) (time.Time, error) {
	conn, err := net.DialTimeout("udp4", addr, timeout)
	if err != nil {
		return time.Time{}, err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(timeout))

	req := make([]byte, 48)
	req[0] = 0x23 // LI=0, VN=4, Mode=3 (client)

	t1 := time.Now()
	if _, err := conn.Write(req); err != nil {
		return time.Time{}, err
	}

	resp := make([]byte, 48)
	n, err := conn.Read(resp)
	rtt := time.Since(t1)
	if err != nil || n < 48 {
		return time.Time{}, fmt.Errorf("read failed: %v", err)
	}

	stratum := resp[1]
	mode := resp[0] & 0x07
	if mode != 4 || stratum == 0 || stratum > 15 {
		return time.Time{}, fmt.Errorf("invalid ntp reply mode=%d stratum=%d", mode, stratum)
	}

	secs := binary.BigEndian.Uint32(resp[40:44])
	frac := binary.BigEndian.Uint32(resp[44:48])
	if secs < ntpEpochOffset+1700000000 { // sanity check: after Nov 2023
		return time.Time{}, fmt.Errorf("insane ntp timestamp: %d", secs)
	}

	unixSec := int64(secs) - ntpEpochOffset
	nsec := (int64(frac) * 1e9) >> 32
	// Compensate for half RTT
	t := time.Unix(unixSec, nsec).Add(rtt / 2)
	return t, nil
}

func main() {
	checkOnly := flag.Bool("check", false, "query NTP servers and print offset without modifying system clock")
	flag.Parse()

	servers := flag.Args()
	if len(servers) == 0 {
		servers = []string{
			"92.255.126.144:123",
			"92.255.126.135:123",
			"92.255.126.143:123",
			"162.159.200.1:123",
			"216.239.35.0:123",
			"ntp.yantp.net:123",
		}
	}

	type res struct {
		t    time.Time
		addr string
	}
	ch := make(chan res, 1)
	done := make(chan struct{})
	var wg sync.WaitGroup
	launchWave := func(timeout time.Duration) {
		for _, s := range servers {
			wg.Add(1)
			go func(addr string) {
				defer wg.Done()
				if t, err := queryNTP(addr, timeout); err == nil {
					select {
					case ch <- res{t: t, addr: addr}:
					default:
					}
				}
			}(s)
		}
	}

	launchWave(1200 * time.Millisecond)

	// Retry once at 200ms if the first post-DHCP UDP/ARP wave drops a packet.
	retryTimer := time.NewTimer(200 * time.Millisecond)
	var r res
	var ok bool
	select {
	case r = <-ch:
		retryTimer.Stop()
		ok = true
	case <-retryTimer.C:
		launchWave(1000 * time.Millisecond)
		go func() {
			wg.Wait()
			close(done)
		}()
		select {
		case r = <-ch:
			ok = true
		case <-done:
			select {
			case r = <-ch:
				ok = true
			default:
			}
		}
	}
	if !ok {
		os.Exit(1)
	}

	if *checkOnly {
		offset := time.Until(r.t)
		fmt.Printf("ntp %s -> %s (offset %s)\n", r.addr, r.t.UTC().Format(time.RFC3339Nano), offset.Round(time.Microsecond))
		return
	}

	if err := setSystemClock(r.t); err != nil {
		fmt.Fprintf(os.Stderr, "settimeofday failed: %v\n", err)
		os.Exit(2)
	}
	fmt.Printf("synced %s -> %s\n", r.addr, r.t.UTC().Format(time.RFC3339Nano))
}
