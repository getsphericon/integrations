// Package orderfact holds what the adapters that report orders share.
package orderfact

import (
	"crypto/sha256"
	"encoding/hex"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/protobuf/proto"
)

// DeliveryID names a delivery by the snapshot it carries: a retry of the same snapshot keeps it, and
// any change, such as another refund, gives another.
func DeliveryID(order *v1.Order) (string, error) {
	snapshot, err := proto.MarshalOptions{Deterministic: true}.Marshal(order)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(snapshot)
	return "order:" + hex.EncodeToString(sum[:]), nil
}
