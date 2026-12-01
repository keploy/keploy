// Command rawh2dep is a raw h2c upstream for watch_open_at_stop E9 whose watch
// answer sends its HEADERS frame, then a DATA frame header declaring -payload
// bytes with only the first -sent bytes of its payload (a DATA frame split
// across the recording stop), then holds the stream open.
//
// Stream order: first request = plain config fetch (full 200 JSON answer),
// every later request = the watch stream.
package main

import (
	"bufio"
	"encoding/binary"
	"flag"
	"io"
	"log"
	"net"
	"strings"
	"sync"
)

const preface = "PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n"

func lit(name, value string) []byte {
	b := []byte{0x00, byte(len(name))}
	b = append(b, name...)
	b = append(b, byte(len(value)))
	return append(b, value...)
}

func hdr(n int, typ, flags byte, sid uint32) []byte {
	h := make([]byte, 9)
	h[0], h[1], h[2] = byte(n>>16), byte(n>>8), byte(n)
	h[3], h[4] = typ, flags
	binary.BigEndian.PutUint32(h[5:], sid&0x7fffffff)
	return h
}

func serve(c net.Conn, payload string, sent int) {
	defer c.Close()
	br := bufio.NewReader(c)
	p := make([]byte, len(preface))
	if _, err := io.ReadFull(br, p); err != nil || string(p) != preface {
		log.Printf("rawh2dep: bad preface from %s: %v", c.RemoteAddr(), err)
		return
	}
	var mu sync.Mutex
	wedged := false
	write := func(typ, flags byte, sid uint32, pl []byte) {
		mu.Lock()
		defer mu.Unlock()
		if wedged {
			return
		}
		_, _ = c.Write(append(hdr(len(pl), typ, flags, sid), pl...))
	}
	write(0x4, 0, 0, nil)
	reqs := 0
	var watchSID uint32
	for {
		h := make([]byte, 9)
		if _, err := io.ReadFull(br, h); err != nil {
			if watchSID != 0 {
				log.Printf("h2dep: watch ended by client (stream %d): %v", watchSID, err)
			}
			return
		}
		n := int(h[0])<<16 | int(h[1])<<8 | int(h[2])
		typ, flags := h[3], h[4]
		sid := binary.BigEndian.Uint32(h[5:]) & 0x7fffffff
		pl := make([]byte, n)
		if _, err := io.ReadFull(br, pl); err != nil {
			return
		}
		switch typ {
		case 0x4:
			if flags&0x1 == 0 {
				write(0x4, 0x1, 0, nil)
			}
		case 0x6:
			if flags&0x1 == 0 {
				write(0x6, 0x1, 0, pl)
			}
		case 0x1:
			reqs++
			if reqs == 1 {
				body := `{"name":"app-config","version":1,"keys":{"baseURL":"http://docs.internal/v1"}}`
				hb := append([]byte{0x88}, lit("content-type", "application/json")...)
				write(0x1, 0x4, sid, hb)
				write(0x0, 0x1, sid, []byte(body))
				log.Printf("h2dep: plain fetch proto=HTTP/2.0 stream=%d", sid)
				continue
			}
			watchSID = sid
			hb := []byte{0x88}
			hb = append(hb, lit("content-type", "application/json")...)
			hb = append(hb, lit("x-config-bucket-version", "1")...)
			hb = append(hb, lit("x-watch-mode", "h2-after-head")...)
			write(0x1, 0x4, sid, hb)
			log.Printf("h2dep: watch head sent proto=HTTP/2.0 stream=%d", sid)
			mu.Lock()
			_, _ = c.Write(append(hdr(len(payload), 0x0, 0, sid), payload[:sent]...))
			wedged = true
			mu.Unlock()
			log.Printf("h2dep: watch open proto=HTTP/2.0 stream=%d (DATA frame split: declared %d, sent %d)", sid, len(payload), sent)
		case 0x3:
			log.Printf("rawh2dep: RST_STREAM stream=%d", sid)
			if sid == watchSID {
				log.Printf("h2dep: watch ended by client (stream %d, RST_STREAM)", sid)
			}
		case 0x7:
			log.Printf("rawh2dep: GOAWAY")
		}
	}
}

func main() {
	listen := flag.String("listen", "127.0.0.1:9199", "address")
	payload := flag.String("payload", `{"event":"init","pad":"0123456789"}`, "DATA payload the frame header declares")
	sent := flag.Int("sent", 10, "payload bytes actually sent before the hold")
	flag.Parse()
	if *sent < 0 || *sent > len(*payload) || strings.TrimSpace(*payload) == "" {
		log.Fatalf("rawh2dep: bad -sent %d for payload of %d", *sent, len(*payload))
	}
	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		log.Fatalf("rawh2dep: listen: %v", err)
	}
	log.Printf("rawh2dep: listening h2c on %s", ln.Addr())
	for {
		c, err := ln.Accept()
		if err != nil {
			log.Fatalf("rawh2dep: accept: %v", err)
		}
		go serve(c, *payload, *sent)
	}
}
