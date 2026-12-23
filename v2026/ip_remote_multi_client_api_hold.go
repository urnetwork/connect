package connect

// A held api generator gives no destination at all: no discovery, no named
// provider, no restored identity and no backup, so its windows stay empty and
// nothing leaves the multi client. The sdk holds a device that waits for its
// unique exit (POST /network/client-exit): the device must not exit through a
// provider the platform has not given it, and must not fall back to the local
// route either, so it keeps a multi client that carries nothing until the
// exit arrives and the device connects through it.

// Holds or releases the generator's destinations. A destination asked for
// after the hold gets none; a window keeps the clients it already has, which
// a held generator's windows never get.
func (self *ApiMultiClientGenerator) SetDestinationHold(hold bool) {
	self.destinationHold.Store(hold)
}

// Whether the generator is held (SetDestinationHold).
func (self *ApiMultiClientGenerator) DestinationHold() bool {
	return self.destinationHold.Load()
}
