/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package controller

import (
	"encoding/json"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	"github.com/gentian-org/gentian-os/internal/dispatcher"
)

// aboutOf is what an installed action is, as its profile states it, for the
// dispatcher's table: where its build's source is, the credentials it is
// given and the network it asks for. A credential is said by its name, its
// description and its fields' keys; never where its value is kept.
func aboutOf(profile *gentianov1alpha1.ComponentProfile) dispatcher.About {
	about := dispatcher.About{Source: profile.Annotations[dispatcher.AnnotationSource]}
	if secrets := profile.Spec.Secrets; secrets != nil {
		for _, supplied := range secrets.Supplied {
			credential := dispatcher.Credential{
				Name: supplied.Name, DisplayName: supplied.DisplayName, Description: supplied.Description,
			}
			for _, field := range supplied.Fields {
				credential.Fields = append(credential.Fields, field.Key)
			}
			about.Credentials = append(about.Credentials, credential)
		}
	}
	if privileges := profile.Privileges(); privileges != nil {
		for _, egress := range privileges.Egress {
			network := dispatcher.Network{
				Name: egress.Name, Reason: egress.Reason,
				Hosts: egress.Hosts, HostsAtApproval: egress.HostsAtApproval,
			}
			if egress.Rule != nil {
				if raw, err := json.Marshal(egress.Rule); err == nil {
					network.Rule = raw
				}
			}
			about.Network = append(about.Network, network)
		}
	}
	return about
}
