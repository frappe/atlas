// Command atlas-console-bridge opens virtual machine consoles on Metal for atlas-console.
package main

import (
	"flag"
	"log"
	"net"
	"net/http"
	"time"

	"github.com/frappe/atlas/services/atlas-console/internal/bridge"
)

func main() {
	log.SetFlags(0)
	socket := flag.String("socket", "", "Unix socket to listen on")
	site := flag.String("site", "", "Atlas site that issues the tickets")
	redisAddress := flag.String("redis-address", "", "address of the Redis cache of the bench")
	tlsDirectory := flag.String("tls-directory", "", "directory with ca.crt, atlas.crt and atlas.key")
	flag.Parse()

	metal, err := bridge.NewMetalClient(*tlsDirectory)
	if err != nil {
		log.Fatal(err)
	}
	listener, err := net.Listen("unix", *socket)
	if err != nil {
		log.Fatal(err)
	}

	server := &http.Server{
		Handler:           bridge.New(bridge.NewTicketStore(*redisAddress, *site), metal),
		ReadHeaderTimeout: 5 * time.Second,
		MaxHeaderBytes:    8 << 10,
	}
	log.Fatal(server.Serve(listener))
}
