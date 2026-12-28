package connect

// What the client extender directory holds, counted as it changes (owner
// 2026-12-19: count all, limit the big).
//
// The directory belongs to its network space, which exists before any device
// and its ledgers and can be shared by several, so no device's ledger can be
// charged for it. It counts itself instead, and each device on the space
// reports the count as part of its memory (sdk DeviceLocal.MemoryUsed), as it
// does the process's pools (pool_retained.go). It is counted and never
// refused: the directory's caps bound it (ExtenderDirectorySettings).
//
// Every part is counted at the slot the heap gives it: each identity with its
// signed messages, their decoded bodies and the store's encodings, each known
// address, the texts a snapshot made of both, the vouched keys, the tier index,
// the feed's partitions, the apply times and the block evidence. A map keeps
// the size it grew to when entries leave, until it is made again
// (putHeldEntry), and a slice its capacity, so both are counted by that. An
// entry that leaves gives back its own bytes; a reset and a close give back
// the maps' too.
//
// An event settles what it moved, not the whole: an identity carries its own
// count, which is taken again when one of its messages is replaced, dropped or
// encoded for the store, and the rest is read off the containers' sizes. So an
// apply and a dial outcome pay the same whatever the directory holds, and a
// reader takes no lock, which the memory brake must not wait on: a root key
// change verifies every record under the state lock.
//
// What the subscribers have queued is counted beside it, less what the directory
// holds itself (net_extender_directory_queued.go).
//
// Not counted: for the length of a load or a save, the copies it reads and
// writes.

import (
	"crypto/ed25519"
	"encoding/hex"
	"maps"
	"net/netip"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/urnetwork/connect/v2026/protocol"
)

// What the directory counts. The counts are under the directory's state lock,
// but for the two the readers sum, which any goroutine may read.
type extenderDirectoryHeld struct {
	// the counts of the identities in keyHexRecords
	// (extenderDirectoryRecord.heldByteCount)
	keyRecordsByteCount ByteCount
	// the texts of the addresses in ipAddresses (extenderAddressText)
	addressTextsByteCount ByteCount
	// the entries put in each map since it was made (putHeldEntry)
	keyHexRecordPutCount int
	ipAddressPutCount    int
	ipInUsePutCount      int

	// all the directory holds, as last settled
	byteCount atomic.Int64
	// what the messages being applied now take (countApplying)
	applyingByteCount atomic.Int64
}

// Puts an entry in a map the directory holds, whose bytes are
// heldMapByteCount(putCount): putCount is the entries put in it since it was
// made. A map never shrinks, and its deletes leave slots neither free nor
// held, so entries that come and go one for one can double it, and more than
// once. A map that more than half its entries have left is made again at its
// next put, so one takes at most the slots of twice the entries it holds, and
// never more than the entries put in it need. The copy costs each put a
// constant share.
func putHeldEntry[K comparable, V any](entries *map[K]V, putCount *int, key K, value V) {
	if _, ok := (*entries)[key]; !ok {
		// a map of one group of slots frees each slot outright
		if 8 < *putCount && 2*len(*entries) < *putCount {
			keptEntries := make(map[K]V, len(*entries)+1)
			maps.Copy(keptEntries, *entries)
			*entries = keptEntries
			*putCount = len(keptEntries)
		}
		*putCount += 1
	}
	(*entries)[key] = value
}

// What a map that putCount entries of entryByteCount each were put in takes
// (mapByteCount), as the heap gives it: past 1024 slots a map is split in
// tables of that many, and each table's slots are one object.
func heldMapByteCount(putCount int, entryByteCount ByteCount) ByteCount {
	const maxTableSlotCount = 1024
	byteCount := mapByteCount(putCount, entryByteCount)
	maxTableByteCount := maxTableSlotCount / 8 * (8 + 8*entryByteCount)
	if byteCount <= maxTableByteCount {
		return HeapObjectByteCount(int(byteCount))
	}
	return byteCount / maxTableByteCount * HeapObjectByteCount(int(maxTableByteCount))
}

// What the directory holds, what the messages it is applying take, and what its
// subscribers have queued that it does not hold. It takes no lock and
// allocates nothing.
func (self *ExtenderDirectory) HeldByteCount() ByteCount {
	return self.held.byteCount.Load() + self.held.applyingByteCount.Load() + self.queuedByteCount()
}

// What an empty directory holds beside its structure and its settings: its
// monitors, channels, map headers, context and root keys, and its save loop's
// goroutine and timer. 1.4 KiB measured, the same whatever the directory
// holds; a size of this build's structures, not a tunable.
const extenderDirectoryFixedByteCount ByteCount = 2 * 1024

// The heap slot of a T.
func heapSlotByteCount[T any]() ByteCount {
	var value *T
	return HeapObjectByteCount(int(unsafe.Sizeof(*value)))
}

// The heap slot of byteCount bytes that hold no pointer, a string or a slice of
// numbers. The heap packs those under 16 bytes in blocks of 16, and a block
// lives as long as any of them, so each counts as its block.
func heapBlockByteCount(byteCount int) ByteCount {
	const blockByteCount = 16
	if 0 < byteCount && byteCount < blockByteCount {
		return blockByteCount
	}
	return HeapObjectByteCount(byteCount)
}

// Holds an identity new to the directory.
func (self *ExtenderDirectory) putKeyRecordWithLock(keyHex string, keyRecord *extenderDirectoryRecord) {
	keyRecord.keyHex = keyHex
	putHeldEntry(&self.keyHexRecords, &self.held.keyHexRecordPutCount, keyHex, keyRecord)
}

// Holds an address new to the directory.
func (self *ExtenderDirectory) putAddressWithLock(address *extenderDirectoryAddress) {
	putHeldEntry(&self.ipAddresses, &self.held.ipAddressPutCount, address.ip, address)
}

// Lets go of a known address, with its texts.
func (self *ExtenderDirectory) deleteAddressWithLock(address *extenderDirectoryAddress) {
	if address.text != nil {
		self.held.addressTextsByteCount -= address.text.byteCount()
	}
	delete(self.ipAddresses, address.ip)
}

// What the texts of one address hold.
func (self *extenderAddressText) byteCount() ByteCount {
	return heapSlotByteCount[extenderAddressText]() +
		heapBlockByteCount(len(self.ip)) +
		heapBlockByteCount(len(self.colorHex))
}

// Takes the count of one held identity again, and its place in the feed's
// partitions, after what it holds changed. The change is published by the next
// settleHeldWithLock.
func (self *ExtenderDirectory) countKeyRecordWithLock(keyRecord *extenderDirectoryRecord) {
	self.feedPartitionUpdateWithLock(keyRecord)
	byteCount := keyRecord.byteCount()
	self.held.keyRecordsByteCount += byteCount - keyRecord.heldByteCount
	keyRecord.heldByteCount = byteCount
}

// Publishes what the directory holds now. Every change to it ends here, in the
// locked scope that made it; most through changedWithLock and
// counterChangedWithLock.
func (self *ExtenderDirectory) settleHeldWithLock() {
	const (
		stringByteCount  = ByteCount(unsafe.Sizeof(""))
		pointerByteCount = ByteCount(unsafe.Sizeof(uintptr(0)))
		ipByteCount      = ByteCount(unsafe.Sizeof(netip.Addr{}))
		timeByteCount    = ByteCount(unsafe.Sizeof(time.Time{}))
	)
	keyHexByteCount := HeapObjectByteCount(hex.EncodedLen(ed25519.PublicKeySize))
	byteCount := heapSlotByteCount[ExtenderDirectory]() + heapSlotByteCount[ExtenderDirectorySettings]() +
		extenderDirectoryFixedByteCount

	byteCount += self.held.keyRecordsByteCount +
		heldMapByteCount(self.held.keyHexRecordPutCount, stringByteCount+pointerByteCount)
	byteCount += ByteCount(len(self.ipAddresses))*heapSlotByteCount[extenderDirectoryAddress]() +
		self.held.addressTextsByteCount +
		heldMapByteCount(self.held.ipAddressPutCount, ipByteCount+pointerByteCount)
	byteCount += heldMapByteCount(self.held.ipInUsePutCount, ipByteCount+pointerByteCount)
	byteCount += self.vouched.byteCount()
	for _, keyHexes := range self.tierPoolKeyHexes {
		byteCount += HeapObjectByteCount(cap(keyHexes) * int(stringByteCount))
	}
	byteCount += HeapObjectByteCount(cap(self.eventTimes) * int(timeByteCount))
	byteCount += HeapObjectByteCount(cap(self.feedPartitions.openCounts) * int(unsafe.Sizeof(int(0))))
	// a bool takes a word of its slot
	byteCount += ByteCount(len(self.keptKeyHexes))*keyHexByteCount +
		heldMapByteCount(len(self.keptKeyHexes), stringByteCount+pointerByteCount) +
		heldMapByteCount(len(self.gated.fallbackSeenKeyHexes), stringByteCount+pointerByteCount)
	if subscribers := self.subscribers.Load(); subscribers != nil {
		byteCount += subscribers.byteCount()
		self.settleQueuedWithLock(subscribers)
	}
	// a quiet key can outlive its record, and then holds its hex alone
	byteCount += ByteCount(len(self.blockEvidence.suspects))*heapSlotByteCount[extenderBlockSuspect]() +
		heldMapByteCount(self.blockEvidence.suspectPutCount, stringByteCount+pointerByteCount) +
		ByteCount(len(self.blockEvidence.quietUntilTimes))*keyHexByteCount +
		heldMapByteCount(self.blockEvidence.quietPutCount, stringByteCount+timeByteCount)

	self.held.byteCount.Store(byteCount)
}

// What the vouched keys hold: the heap's array and the index.
func (self *extenderVouchedKeys) byteCount() ByteCount {
	return HeapObjectByteCount(cap(self.entries)*int(unsafe.Sizeof(extenderVouchedKey{}))) +
		heldMapByteCount(self.keyIndexPutCount, ByteCount(unsafe.Sizeof(extenderVouchedKey{}.publicKey)+unsafe.Sizeof(int(0))))
}

// What one identity holds beside its place in the directory's map: its entry,
// its key, the addresses it lists, and its signed messages with their decoded
// bodies and the store's encodings.
func (self *extenderDirectoryRecord) byteCount() ByteCount {
	byteCount := heapSlotByteCount[extenderDirectoryRecord]() +
		heapBlockByteCount(len(self.keyHex)) +
		heapBlockByteCount(len(self.publicKeyText)) +
		HeapObjectByteCount(cap(self.ips)*int(unsafe.Sizeof(netip.Addr{})))
	if self.recordBody == nil || unsafe.SliceData(self.publicKey) != unsafe.SliceData(self.recordBody.PublicKey) {
		// not the body's own
		byteCount += heapBlockByteCount(cap(self.publicKey))
	}

	byteCount += heapBlockByteCount(cap(self.storeRecordBytes))
	if record := self.record; record != nil {
		byteCount += heapSlotByteCount[protocol.ExtenderRecord]() +
			extenderSignedFieldsByteCount(self.storeRecordBytes,
				[4][]byte{record.Body, record.RootSignature, record.RootKeyId, record.PostQuantumProof}) +
			heapBlockByteCount(len(record.ProtoReflect().GetUnknown()))
	}
	if self.storeRecord != nil && self.storeRecord != self.record {
		// the message the last save encoded, until the next one
		byteCount += heapSlotByteCount[protocol.ExtenderRecord]()
	}
	if self.recordBody != nil {
		byteCount += extenderRecordBodyByteCount(self.recordBody)
	}

	byteCount += heapBlockByteCount(cap(self.storeRevocationBytes))
	if revocation := self.revocation; revocation != nil {
		byteCount += heapSlotByteCount[protocol.ExtenderRevocation]() +
			extenderSignedFieldsByteCount(self.storeRevocationBytes,
				[4][]byte{revocation.Body, revocation.RootSignature, revocation.RootKeyId, revocation.PostQuantumProof}) +
			heapBlockByteCount(len(revocation.ProtoReflect().GetUnknown()))
	}
	if self.storeRevocation != nil && self.storeRevocation != self.revocation {
		byteCount += heapSlotByteCount[protocol.ExtenderRevocation]()
	}
	if self.revocationBody != nil {
		byteCount += extenderRevocationBodyByteCount(self.revocationBody)
	}
	return byteCount
}

// What the byte fields of a signed message hold beside the store's encoding of
// it, which they are slices of once it is made (storeBytesWithLock).
func extenderSignedFieldsByteCount(encoding []byte, fields [4][]byte) ByteCount {
	start := uintptr(unsafe.Pointer(unsafe.SliceData(encoding)))
	end := start + uintptr(len(encoding))
	byteCount := ByteCount(0)
	for _, field := range fields {
		if p := uintptr(unsafe.Pointer(unsafe.SliceData(field))); start <= p && p < end {
			continue
		}
		byteCount += heapBlockByteCount(cap(field))
	}
	return byteCount
}

// What a record's decoded body holds: every field of the message that is not
// in its structure.
func extenderRecordBodyByteCount(body *protocol.ExtenderRecordBody) ByteCount {
	const (
		stringByteCount  = int(unsafe.Sizeof(""))
		pointerByteCount = int(unsafe.Sizeof(uintptr(0)))
		portByteCount    = int(unsafe.Sizeof(uint32(0)))
	)
	stringsByteCount := func(values []string) ByteCount {
		byteCount := HeapObjectByteCount(cap(values) * stringByteCount)
		for _, value := range values {
			byteCount += heapBlockByteCount(len(value))
		}
		return byteCount
	}
	byteCount := heapSlotByteCount[protocol.ExtenderRecordBody]() +
		heapBlockByteCount(cap(body.PublicKey)) +
		heapBlockByteCount(len(body.DnsTld)) +
		heapBlockByteCount(len(body.CountryCode)) +
		heapBlockByteCount(len(body.NetworkHost)) +
		heapBlockByteCount(cap(body.DnsPorts)*portByteCount) +
		heapBlockByteCount(len(body.ContinentCode)) +
		heapBlockByteCount(cap(body.WebRtcClientId)) +
		heapBlockByteCount(cap(body.RealityPublicKey)) +
		heapBlockByteCount(len(body.CanaryChannel)) +
		heapBlockByteCount(cap(body.MeasurementId)) +
		stringsByteCount(body.RequiredCapabilities) +
		heapBlockByteCount(len(body.ProtoReflect().GetUnknown()))
	byteCount += HeapObjectByteCount(cap(body.Addresses) * pointerByteCount)
	for _, address := range body.Addresses {
		byteCount += heapSlotByteCount[protocol.ExtenderAddress]() +
			heapBlockByteCount(len(address.Ip)) +
			stringsByteCount(address.Carriers) +
			heapBlockByteCount(cap(address.DnsPorts)*portByteCount) +
			heapBlockByteCount(len(address.ProtoReflect().GetUnknown()))
	}
	return byteCount
}

// A signed record or revocation, whose fields are nil-safe to read.
type extenderSignedMessage interface {
	GetBody() []byte
	GetRootSignature() []byte
	GetRootKeyId() []byte
	GetPostQuantumProof() []byte
}

// The count of one signed message while it is applied.
type extenderApplyingCount struct {
	directory *ExtenderDirectory
	byteCount ByteCount
}

// Counts what one signed message takes from its apply on, until finish: the
// buffer it was decoded from, the message, and the bytes its signature is
// checked over, and with add its decoded body. By then the directory holds the
// message, or has dropped it.
func (self *ExtenderDirectory) countApplying(message extenderSignedMessage) extenderApplyingCount {
	body := message.GetBody()
	fields := [4][]byte{body, message.GetRootSignature(), message.GetRootKeyId(), message.GetPostQuantumProof()}
	wireByteCount := 0
	for _, field := range fields {
		wireByteCount += len(field)
	}
	applying := extenderApplyingCount{directory: self}
	applying.add(HeapObjectByteCount(wireByteCount) +
		// a revocation's message is the same size
		heapSlotByteCount[protocol.ExtenderRecord]() + extenderSignedFieldsByteCount(nil, fields) +
		HeapObjectByteCount(len(ExtenderRecordSignatureDomain)+len(body)))
	return applying
}

func (self *extenderApplyingCount) add(byteCount ByteCount) {
	self.byteCount += byteCount
	self.directory.held.applyingByteCount.Add(byteCount)
}

func (self *extenderApplyingCount) finish() {
	self.directory.held.applyingByteCount.Add(-self.byteCount)
	self.byteCount = 0
}

// What a revocation's decoded body holds.
func extenderRevocationBodyByteCount(body *protocol.ExtenderRevocationBody) ByteCount {
	return heapSlotByteCount[protocol.ExtenderRevocationBody]() +
		heapBlockByteCount(cap(body.PublicKey)) +
		heapBlockByteCount(len(body.NetworkHost)) +
		heapBlockByteCount(len(body.ProtoReflect().GetUnknown()))
}
