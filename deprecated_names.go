package connect

import "time"

// Names that no longer do anything. They stay so that a program written
// against an earlier release still builds, and go with the next module path.

// Deprecated: a client keeps no audits about its peers any more. Nothing
// fills one in.
type PeerAudit struct {
	Abuse               bool
	BadContractCount    int
	DiscardedByteCount  ByteCount
	DiscardedCount      int
	BadMessageByteCount ByteCount
	BadMessageCount     int
	SendByteCount       ByteCount
	SendCount           int
	ResendByteCount     ByteCount
	ResendCount         int
}

// Deprecated: see PeerAudit.
func NewPeerAudit(startTime time.Time) *PeerAudit {
	return &PeerAudit{}
}

// Deprecated: sends nothing. See PeerAudit.
type SequencePeerAudit struct{}

// Deprecated: see SequencePeerAudit.
func NewSequencePeerAudit(client *Client, source TransferPath, maxAuditDuration time.Duration) *SequencePeerAudit {
	return &SequencePeerAudit{}
}

// Deprecated: has no effect. See SequencePeerAudit.
func (self *SequencePeerAudit) SetStreamId(streamId Id) {}

// Deprecated: has no effect and does not call the callback, as when a client
// sent no audits. See SequencePeerAudit.
func (self *SequencePeerAudit) Update(callback func(*PeerAudit)) {}

// Deprecated: has no effect. See SequencePeerAudit.
func (self *SequencePeerAudit) Complete() {}

// Deprecated: has no effect. See PeerAudit.
func (self *Client) ReportAbuse(source TransferPath) {}

// Deprecated: every contract is kept under its full key. This is the key with
// its destination only.
func (self ContractKey) Legacy() ContractKey {
	return ContractKey{
		Destination: self.Destination,
	}
}

// Deprecated: a resend budget has the size it is given.
func (self *SendBufferSettings) ResendQueueBudgetByteCount(byteCount ByteCount, parented bool) ByteCount {
	return byteCount
}

// Deprecated: the same as ScaledRtt, which times every retransmit.
func (self *RttWindow) DeviationRtt() time.Duration {
	return self.ScaledRtt()
}
