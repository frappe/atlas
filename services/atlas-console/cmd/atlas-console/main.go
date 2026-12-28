// Command atlas-console is the public server for virtual machine consoles. nginx ends TLS in front of it.
package main

import (
	"flag"
	"log"
	"net"
	"net/http"
	"time"

	"github.com/frappe/atlas/services/atlas-console/internal/public"
)

func main() {
	log.SetFlags(0)
	socket := flag.String("socket", "", "Unix socket to listen on")
	domain := flag.String("domain", "", "public name of the console")
	bridgeSocket := flag.String("bridge-socket", "", "Unix socket of atlas-console-bridge")
	flag.Parse()

	handler, err := public.NewServer(*domain, *bridgeSocket)
	if err != nil {
		log.Fatal(err)
	}
	listener, err := net.Listen("unix", *socket)
	if err != nil {
		log.Fatal(err)
	}

	server := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		MaxHeaderBytes:    8 << 10,
	}
	log.Fatal(server.Serve(listener))
}
