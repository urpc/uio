/*
 * Copyright 2024 the urpc project
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *      https://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package main

import (
	"log"
	"net/http"

	"github.com/urpc/uio/uws"
)

type echoHandler struct{}

func (echoHandler) OnOpen(*uws.Conn) {}

func (echoHandler) OnMessage(conn *uws.Conn, message uws.Message) {
	_ = conn.Send(message.Type(), message.Bytes())
}

func (echoHandler) OnClose(*uws.Conn, uws.CloseEvent) {}

func main() {
	server := uws.NewServer(uws.Options{Handler: echoHandler{}})
	serveErr := make(chan error, 1)
	go func() {
		serveErr <- server.Serve()
	}()
	select {
	case <-server.Ready():
	case err := <-serveErr:
		log.Fatal(err)
	}

	http.Handle("/ws", server)
	log.Fatal(http.ListenAndServe(":8080", nil))
}
