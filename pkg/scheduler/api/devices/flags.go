/*
Copyright 2026 The Volcano Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package devices

import "sync/atomic"

// DeviceFlags holds an immutable snapshot of device-sharing enablement flags.
type DeviceFlags struct {
	GPUSharingEnable            bool
	GPUNumberEnable             bool
	VGPUEnable                  bool
	AscendMindClusterVNPUEnable bool
	AscendHAMiVNPUEnable        bool
	NodeLockEnable              bool
}

var currentFlags atomic.Pointer[DeviceFlags]

// GetDeviceFlags returns the current immutable snapshot of device enablement flags.
func GetDeviceFlags() DeviceFlags {
	if flags := currentFlags.Load(); flags != nil {
		return *flags
	}
	return DeviceFlags{}
}

// SetDeviceFlags atomically publishes a new snapshot of device enablement flags
// when it differs from the current snapshot.
func SetDeviceFlags(flags DeviceFlags) {
	if GetDeviceFlags() != flags {
		next := flags
		currentFlags.Store(&next)
	}
}
