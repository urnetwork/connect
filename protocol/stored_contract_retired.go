// StoredContract fields retired from the schema (transfer.proto). A platform
// from before their retirement still writes them, so a reader that refuses
// fields it does not understand must still accept these: they are understood,
// and ignored.
package protocol

import (
	"google.golang.org/protobuf/encoding/protowire"
)

// The field that carried the payer's priority, for the old idea that paid
// traffic earned the provider more and should be prioritized. A missing value
// means no priority.
const retiredStoredContractPriorityFieldNumber = protowire.Number(6)

// Whether the stored contract holds a field this version does not understand.
// A retired field is not one of them.
func storedContractHasUnsupportedFields(stored *StoredContract) bool {
	unknown := stored.ProtoReflect().GetUnknown()
	for 0 < len(unknown) {
		number, wireType, n := protowire.ConsumeTag(unknown)
		if n < 0 {
			return true
		}
		unknown = unknown[n:]
		n = protowire.ConsumeFieldValue(number, wireType, unknown)
		if n < 0 {
			return true
		}
		unknown = unknown[n:]
		if number != retiredStoredContractPriorityFieldNumber {
			return true
		}
	}
	return false
}
