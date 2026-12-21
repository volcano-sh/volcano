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

import (
	"sync"
	"testing"
)

func TestDeviceFlagsConcurrentAccess(t *testing.T) {
	orig := GetDeviceFlags()
	t.Cleanup(func() { SetDeviceFlags(orig) })

	SetDeviceFlags(DeviceFlags{})

	const iterations = 200
	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		for i := 0; i < iterations; i++ {
			SetDeviceFlags(DeviceFlags{
				GPUSharingEnable:            i%2 == 0,
				GPUNumberEnable:             i%2 == 1,
				VGPUEnable:                  i%3 == 0,
				AscendMindClusterVNPUEnable: i%4 == 0,
				AscendHAMiVNPUEnable:        i%5 == 0,
				NodeLockEnable:              i%2 == 0,
			})
		}
	}()

	go func() {
		defer wg.Done()
		for i := 0; i < iterations; i++ {
			flags := GetDeviceFlags()
			_ = flags.GPUSharingEnable || flags.GPUNumberEnable || flags.VGPUEnable ||
				flags.AscendMindClusterVNPUEnable || flags.AscendHAMiVNPUEnable || flags.NodeLockEnable
		}
	}()

	wg.Wait()
}
