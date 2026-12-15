package network

// Expose the production wrappers only to the external MQTT integration tests.
var (
	NewTestTCPConn = newTCPConn
	NewTestWSConn  = newWSConn
)
