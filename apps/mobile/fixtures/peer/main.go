// Disposable peer for the manual socket-lifetime check.
package main

import (
	"flag"
	"log"
	"net/http"

	"core/shared/protoapi"
	"core/shared/protocol"
	"github.com/coder/websocket"
)

func main() {
	address := flag.String("listen", "127.0.0.1:8182", "listen address")
	flag.Parse()
	http.HandleFunc(protocol.RPCPath, func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			log.Print(err)
			return
		}
		defer conn.CloseNow()
		log.Printf("opened %s", r.RemoteAddr)
		for {
			_, payload, err := conn.Read(r.Context())
			if err != nil {
				log.Printf("closed %s: %v", r.RemoteAddr, err)
				return
			}
			envelope, err := protoapi.DecodeEnvelope(payload)
			if err != nil {
				log.Print(err)
				return
			}
			log.Printf("received %s on %s; holding reply", envelope.GetCall().GetOperation(), r.RemoteAddr)
		}
	})
	log.Fatal(http.ListenAndServe(*address, nil))
}
