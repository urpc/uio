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

import "github.com/urpc/uio/internal/writecontrol"

// streamWriteAccess embeds the shared private write-control capability,
// symmetric with streamReadAccess.
type streamWriteAccess = writecontrol.Access[streamWriteControlGetter]

type streamWriteControlGetter struct{}

func (streamWriteControlGetter) GetWriteControl(source any) *writecontrol.Control {
	return source.(interface{ streamWriteControl() *writecontrol.Control }).streamWriteControl()
}

func (streamWriteControlGetter) GetWriteState(source any) (writecontrol.StateBits, bool) {
	return source.(interface{ offTurnWriteState() writecontrol.StateBits }).offTurnWriteState(), true
}

func (st *Stream) streamWriteControl() *writecontrol.Control {
	if ctrl := st.writeControl.Load(); ctrl != nil {
		return ctrl
	}
	limit := 0
	if st.sess != nil {
		limit = st.sess.cfg.WindowSize
	}
	ctrl := writecontrol.NewWithLimit(true, limit)
	ctrl.SetStateFunc(st.offTurnWriteState)
	if st.writeControl.CompareAndSwap(nil, ctrl) {
		return ctrl
	}
	return st.writeControl.Load()
}

func (st *Stream) offTurnWriteState() writecontrol.StateBits {
	st.mu.Lock()
	defer st.mu.Unlock()
	var s writecontrol.StateBits
	if st.localFIN {
		s |= writecontrol.StateWriteEnded
	}
	if st.closedLocal {
		s |= writecontrol.StateClosed
	}
	return s
}
