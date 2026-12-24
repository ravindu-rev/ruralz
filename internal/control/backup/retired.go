// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package backup

import "fmt"

// RetiredKey returns the key of BucketRecovery that holds the retirement
// record of the deployment with that storeEpoch, in Unix nanoseconds, so
// the records sort oldest first.
func RetiredKey(epoch uint64) string { return fmt.Sprintf("%s%020d", PrefixRetired, epoch) }
