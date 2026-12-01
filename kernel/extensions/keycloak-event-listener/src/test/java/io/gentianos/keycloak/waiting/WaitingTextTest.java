/*
 * Copyright The Gentian OS Authors.
 *
 * This Source Code Form is subject to the terms of the Mozilla Public
 * License, v. 2.0. If a copy of the MPL was not distributed with this
 * file, You can obtain one at https://mozilla.org/MPL/2.0/.
 *
 * SPDX-License-Identifier: MPL-2.0
 */
package io.gentianos.keycloak.waiting;

import static org.junit.jupiter.api.Assertions.assertEquals;

import org.junit.jupiter.api.Test;

/** The page text the platform writes on a waiting account. */
class WaitingTextTest {

    @Test
    void theTextOfThePagesLanguageElseEnglish() {
        String json = "{\"en\":\"You are number 51\",\"de\":\"Sie sind Nummer 51\"}";
        assertEquals("Sie sind Nummer 51", WaitingRequiredActionFactory.text(json, "de"));
        assertEquals("You are number 51", WaitingRequiredActionFactory.text(json, "fr"));
        assertEquals("You are number 51", WaitingRequiredActionFactory.text(json, null));
    }

    @Test
    void nothingReadableIsNoText() {
        assertEquals("", WaitingRequiredActionFactory.text(null, "en"));
        assertEquals("", WaitingRequiredActionFactory.text("not json", "en"));
        assertEquals("", WaitingRequiredActionFactory.text("{}", "en"));
    }
}
