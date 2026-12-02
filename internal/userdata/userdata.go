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

// Package userdata exposes a zero-allocation boxed userdata setter for
// module-internal protocol subpackages without widening the public uio.Conn
// interface.
package userdata

// Setter is the package-private capability backing Access.
type Setter interface {
	SetUserdataBox(target any, box *any) bool
}

// Access is embedded as a zero-sized field on connection implementations to
// promote the module-internal SetBox capability.
type Access[T Setter] struct{}

func (Access[T]) userdataBoundary(target any, box *any) bool {
	var setter T
	return setter.SetUserdataBox(target, box)
}

// SetBox publishes a pre-boxed immutable *any as target's userdata without
// allocating a new box, when supported by target. The caller must ensure *box
// is never mutated after publishing; a nil box or *box == nil clears userdata.
// Returns false when target does not support boxed userdata.
func SetBox(target any, box *any) bool {
	if access, ok := target.(interface {
		userdataBoundary(any, *any) bool
	}); ok {
		return access.userdataBoundary(target, box)
	}
	return false
}
