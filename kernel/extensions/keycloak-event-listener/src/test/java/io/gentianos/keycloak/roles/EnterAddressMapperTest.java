/*
 * Copyright The Gentian OS Authors.
 *
 * This Source Code Form is subject to the terms of the Mozilla Public
 * License, v. 2.0. If a copy of the MPL was not distributed with this
 * file, You can obtain one at https://mozilla.org/MPL/2.0/.
 *
 * SPDX-License-Identifier: MPL-2.0
 */
package io.gentianos.keycloak.roles;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertNull;

import org.junit.jupiter.api.Test;

class EnterAddressMapperTest {

    @Test
    void theEmailWhenTheAccountHasOne() {
        assertEquals("owner@example.org", EnterAddressMapper.address("owner@example.org", "admin@example.com"));
    }

    @Test
    void theUsernameWhenTheAccountHasNoEmail() {
        assertEquals("admin@example.com", EnterAddressMapper.address(null, "admin@example.com"));
        assertEquals("admin@example.com", EnterAddressMapper.address("  ", "admin@example.com"));
    }

    @Test
    void nothingWhenNeither() {
        assertNull(EnterAddressMapper.address(null, null));
        assertNull(EnterAddressMapper.address("", " "));
    }
}
