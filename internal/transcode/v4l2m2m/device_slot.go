package v4l2m2m

import "golang.org/x/sync/semaphore"

// LocalDeviceSlot serializes access to V4L2 devices in the server process.
var LocalDeviceSlot = semaphore.NewWeighted(1)
