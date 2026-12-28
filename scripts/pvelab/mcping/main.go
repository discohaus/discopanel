package main

import (
	"context"
	"flag"
	"fmt"
	"net"
	"os"
	"strconv"
	"time"

	"github.com/discohaus/discopanel/pkg/minecraft"
)

// Pings a Minecraft server and prints its status
func main() {
	timeout := flag.Duration("timeout", 5*time.Second, "ping timeout")
	flag.Parse()
	if flag.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "usage: mcping [-timeout 5s] host:port")
		os.Exit(2)
	}
	host, portText, err := net.SplitHostPort(flag.Arg(0))
	if err != nil {
		fmt.Fprintf(os.Stderr, "parse address: %v\n", err)
		os.Exit(2)
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		fmt.Fprintf(os.Stderr, "parse port: %v\n", err)
		os.Exit(2)
	}
	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	res, err := minecraft.NewSLPClient(*timeout).Ping(ctx, host, port)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ping %s: %v\n", flag.Arg(0), err)
		os.Exit(1)
	}
	fmt.Printf("version=%q protocol=%d players=%d/%d latency=%dms motd=%q\n",
		res.Version.Name, res.Version.Protocol, res.Players.Online, res.Players.Max, res.LatencyMs, res.Motd)
}
