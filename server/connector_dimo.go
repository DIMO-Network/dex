package server

import (
	"github.com/dexidp/dex/connector/apple"
	"github.com/dexidp/dex/connector/web3"
	"github.com/dexidp/dex/server/connectors"
)

// DIMO's connectors are registered here so that connector.go stays identical to upstream.
func init() { //nolint:gochecknoinits // the alternative is editing upstream's map
	ConnectorsConfig["web3"] = func() connectors.ConnectorConfig { return new(web3.Config) }
	ConnectorsConfig["apple"] = func() connectors.ConnectorConfig { return new(apple.Config) }
}
