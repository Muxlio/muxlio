package main

import (
	"fmt"

	"github.com/muxlio/muxlio-adapters/contract"
)

func checkPolicy(p *contract.AuthorizationPolicy) error {
	if p == nil {
		return fmt.Errorf("execution authorization denied: operator policy is required")
	}
	if err := p.Validate(); err != nil {
		return err
	}
	if p.Mode != "trusted" || p.Isolation != "native" {
		return fmt.Errorf("execution authorization denied: Pi supports trusted native execution only")
	}
	return nil
}
