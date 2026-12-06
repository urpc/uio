//go:build debug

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

// only build tag debug is set, then debugLog will be enabled in compile time
package kcp

func (kcp *KCP) debugLog(logtype KCPLogType, args ...any) {
	if kcp.logmask&logtype == 0 {
		return
	}

	var msg string
	switch logtype {
	case IKCP_LOG_OUTPUT:
		msg = "[KCP OUTPUT]"
	case IKCP_LOG_INPUT:
		msg = "[KCP INPUT]"
	case IKCP_LOG_SEND:
		msg = "[KCP SEND]"
	case IKCP_LOG_RECV:
		msg = "[KCP RECV]"
	case IKCP_LOG_OUT_ACK:
		msg = "[KCP OUTPUT ACK]"
	case IKCP_LOG_OUT_PUSH:
		msg = "[KCP OUTPUT PUSH]"
	case IKCP_LOG_OUT_WASK:
		msg = "[KCP OUTPUT WASK]"
	case IKCP_LOG_OUT_WINS:
		msg = "[KCP OUTPUT WINS]"
	case IKCP_LOG_IN_ACK:
		msg = "[KCP INPUT ACK]"
	case IKCP_LOG_IN_PUSH:
		msg = "[KCP INPUT PUSH]"
	case IKCP_LOG_IN_WASK:
		msg = "[KCP INPUT WASK]"
	case IKCP_LOG_IN_WINS:
		msg = "[KCP INPUT WINS]"
	}
	kcp.log(msg, args...)
}

// kcpTrace guards debugLog calls, so their arguments are not built when off.
const kcpTrace = true
