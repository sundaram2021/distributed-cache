// Command load runs a closed-loop, byte-checked RESP workload against a
// disposable local server. Every worker uses an independent TCP connection.
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net"
	"os"
	"slices"
	"strconv"
	"sync"
	"time"
)

var (
	port    = flag.Int("port", 0, "local RESP port")
	clients = flag.Int("clients", 128, "concurrent connections")
	depth   = flag.Int("depth", 64, "commands per pipeline")
	n       = flag.Int("n", 1048576, "total commands")
	keys    = flag.Int("keys", 8192, "preloaded key count")
	size    = flag.Int("bytes", 128, "bytes per value")
	mode    = flag.String("mode", "mixed", "get, set, mixed (90% GET), or churn (unique SET/DEL pairs)")
)

type op struct{ get, set, reply []byte }

func dial() net.Conn {
	c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", *port), 3*time.Second)
	if err != nil {
		log.Fatal(err)
	}
	return c
}

func exchange(c net.Conn, q, want, buf []byte) {
	if _, err := c.Write(q); err != nil {
		log.Fatal(err)
	}
	got := buf[:len(want)]
	if _, err := io.ReadFull(c, got); err != nil {
		log.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		for i := range got {
			if got[i] != want[i] {
				log.Fatalf("reply mismatch at byte %d: %q", i, got[i:min(i+64, len(got))])
			}
		}
	}
}

func seed() []op {
	if *mode == "churn" {
		return nil
	}
	c := dial()
	defer c.Close()
	c.SetDeadline(time.Now().Add(60 * time.Second))
	ops := make([]op, *keys)
	var q, want []byte
	for i := range ops {
		key := fmt.Sprintf("k%08d", i)
		value := make([]byte, *size)
		rng := rand.New(rand.NewPCG(5, uint64(i)))
		for j := range value {
			value[j] = byte(rng.Uint32())
		}
		reply := fmt.Appendf(nil, "$%d\r\n%s\r\n", len(value), value)
		ops[i] = op{
			get:   fmt.Appendf(nil, "*2\r\n$3\r\nGET\r\n$%d\r\n%s\r\n", len(key), key),
			set:   fmt.Appendf(nil, "*3\r\n$3\r\nSET\r\n$%d\r\n%s\r\n%s", len(key), key, reply),
			reply: reply,
		}
		q = append(q, ops[i].set...)
		want = append(want, "+OK\r\n"...)
		if i%64 == 63 || i == len(ops)-1 {
			exchange(c, q, want, make([]byte, len(want)))
			q, want = q[:0], want[:0]
		}
	}
	return ops
}

func main() {
	flag.Parse()
	if *port <= 0 || *clients < 1 || *depth < 1 || *keys < 1 || *size < 1 || *n <= 0 || *n%((*clients)*(*depth)) != 0 ||
		!slices.Contains([]string{"get", "set", "mixed", "churn"}, *mode) || (*mode == "churn" && *depth%2 != 0) {
		log.Fatal("invalid options: n must be divisible by clients × depth, churn needs even depth")
	}
	ops := seed()
	// Use a different key sequence per client. Warm the connection and
	// validate it before the start barrier, outside the measured interval.
	var ready, done sync.WaitGroup
	ready.Add(*clients)
	done.Add(*clients)
	start := make(chan struct{})
	timings := make([]int64, *n / *depth)
	for worker := range *clients {
		go func() {
			defer done.Done()
			c := dial()
			defer c.Close()
			c.SetDeadline(time.Now().Add(5 * time.Minute))
			exchange(c, []byte("*1\r\n$4\r\nPING\r\n"), []byte("+PONG\r\n"), make([]byte, 7))
			rng := rand.New(rand.NewPCG(1234, uint64(worker)))
			capBytes := (*size + 96) * (*depth)
			q := make([]byte, 0, capBytes)
			want := make([]byte, 0, capBytes)
			buf := make([]byte, capBytes)
			value := bytes.Repeat([]byte{'z'}, *size)
			ready.Done()
			<-start
			for batch := worker; batch < len(timings); batch += *clients {
				q, want = q[:0], want[:0]
				for j := 0; j < *depth; j++ {
					if *mode == "churn" {
						key := strconv.Itoa(batch*(*depth) + j)
						q = fmt.Appendf(q, "*3\r\n$3\r\nSET\r\n$%d\r\n%s\r\n$%d\r\n%s\r\n*2\r\n$3\r\nDEL\r\n$%d\r\n%s\r\n", len(key), key, *size, value, len(key), key)
						want = append(want, "+OK\r\n:1\r\n"...)
						j++
						continue
					}
					op := &ops[rng.IntN(len(ops))]
					if *mode == "set" || (*mode == "mixed" && rng.IntN(10) == 0) {
						q = append(q, op.set...)
						want = append(want, "+OK\r\n"...)
					} else {
						q = append(q, op.get...)
						want = append(want, op.reply...)
					}
				}
				t := time.Now()
				exchange(c, q, want, buf)
				timings[batch] = time.Since(t).Nanoseconds()
			}
		}()
	}
	ready.Wait()
	t := time.Now()
	close(start)
	done.Wait()
	seconds := time.Since(t).Seconds()
	slices.Sort(timings)
	percentile := func(p int) float64 { return float64(timings[(len(timings)*p-1)/100]) / 1e6 }
	if err := json.NewEncoder(os.Stdout).Encode(map[string]any{
		"mode": *mode, "clients": *clients, "depth": *depth, "commands": *n, "bytes": *size,
		"seconds": seconds, "ops_s": int(float64(*n) / seconds), "batch_p50_ms": percentile(50), "batch_p99_ms": percentile(99),
	}); err != nil {
		log.Fatal(err)
	}
}
