// Package spec embeds the public, machine-checkable contracts.
package spec

import _ "embed"

//go:embed accounting-event.v1.schema.json
var AccountingEventV1 []byte

const AccountingEventV1Name = "opensubledger.accounting-event.v1"
