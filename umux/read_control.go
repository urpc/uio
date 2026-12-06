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

package umux

import (
	"net"

	"github.com/urpc/uio/internal/readcontrol"
)

// streamReadAccess embeds the shared private read-control capability without
// adding public fields or controller accessors to Stream's API.
type streamReadAccess = readcontrol.Access[streamReadControlGetter]

type streamReadControlGetter struct{}

func (streamReadControlGetter) GetReadControl(source any) *readcontrol.Control {
	return source.(interface{ streamReadControl() *readcontrol.Control }).streamReadControl()
}

func (st *Stream) streamReadControl() *readcontrol.Control { return st.ensureReadControl() }

// Stream input has its own consumer boundary. A paused stream keeps its
// input and so its receive credit, instead of pausing the shared transport or
// sibling streams. The pause controls OnRead delivery only: a direct Read,
// like a timer callback's read of a paused socket, still reads.
func (st *Stream) checkReadControl() error {
	if st.sess == nil {
		return net.ErrClosed
	}
	st.sess.mu.Lock()
	defer st.sess.mu.Unlock()
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.sess.closed || st.closedLocal {
		return net.ErrClosed
	}
	return nil
}

func (st *Stream) ensureReadControl() *readcontrol.Control {
	if control := st.readControl.Load(); control != nil {
		return control
	}
	control := readcontrol.New(st.checkReadControl, st.Wake)
	if st.readControl.CompareAndSwap(nil, control) {
		return control
	}
	return st.readControl.Load()
}

// PauseRead suppresses subsequent OnRead callbacks for this stream only.
// Timers, session control frames, writes, and other streams continue normally.
func (st *Stream) PauseRead() error {
	return st.ensureReadControl().PauseRead()
}

// ResumeRead releases the application's pause; once no pause remains, a read
// turn hands the stream's buffered input to OnRead. Other owners' pauses stay.
// Without a pause to release it does nothing.
func (st *Stream) ResumeRead() error {
	if err := st.checkReadControl(); err != nil {
		return err
	}
	if control := st.readControl.Load(); control != nil {
		return control.ResumeRead()
	}
	return nil
}

// ReadPaused reports whether the application currently holds this stream paused.
func (st *Stream) ReadPaused() bool { return st.readControl.Load().ReadPaused() }
