/*
 * Copyright The Gentian OS Authors.
 *
 * This Source Code Form is subject to the terms of the Mozilla Public
 * License, v. 2.0. If a copy of the MPL was not distributed with this
 * file, You can obtain one at https://mozilla.org/MPL/2.0/.
 *
 * SPDX-License-Identifier: MPL-2.0
 */
package io.gentianos.keycloak.partners;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertNotEquals;
import static org.junit.jupiter.api.Assertions.assertNull;

import org.junit.jupiter.api.Test;

class PartnerAccountTest {

    private static final String SUBJECT = "773de66a-a016-3fdc-aee0-0f1d2c3b4a59";

    @Test
    void theAccountIsNamedByTheProviderAndTheSubject() {
        assertEquals("partner-shop." + SUBJECT, PartnerAccount.username("partner-shop", SUBJECT));
    }

    @Test
    void theNameIsInLowerCaseAsKeycloakKeepsIt() {
        assertEquals("partner-shop.abc", PartnerAccount.username("Partner-Shop", " ABC "));
    }

    @Test
    void theSameSubjectAtTwoProvidersIsTwoAccounts() {
        assertNotEquals(PartnerAccount.username("partner-a", SUBJECT), PartnerAccount.username("partner-b", SUBJECT));
    }

    @Test
    void nothingMissingMakesAName() {
        assertNull(PartnerAccount.username(null, SUBJECT));
        assertNull(PartnerAccount.username("partner-shop", null));
        assertNull(PartnerAccount.username(" ", SUBJECT));
        assertNull(PartnerAccount.username("partner-shop", ""));
    }

    @Test
    void aNameKeycloakWouldNotTakeIsNotMade() {
        assertNull(PartnerAccount.username("partner-shop", "someone@example.org"));
        assertNull(PartnerAccount.username("partner-shop", "a b"));
        assertNull(PartnerAccount.username("partner-shop", "x".repeat(PartnerAccount.MAX)));
    }
}
