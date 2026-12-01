/*
 * Copyright The Gentian OS Authors.
 *
 * This Source Code Form is subject to the terms of the Mozilla Public
 * License, v. 2.0. If a copy of the MPL was not distributed with this
 * file, You can obtain one at https://mozilla.org/MPL/2.0/.
 *
 * SPDX-License-Identifier: MPL-2.0
 */
package io.gentianos.keycloak.consents;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertTrue;

import java.util.List;
import org.junit.jupiter.api.Test;

/** The consents as the composition writes them into the execution's config. */
class ConsentsTest {

    @Test
    void theTenantsConsentsAreReadWithTheirTextPerLanguage() {
        List<Consents.Consent> got = Consents.parse(
            "[{\"id\":\"contact\",\"version\":\"2026-12\",\"text\":{\"en\":\"I agree\",\"de\":\"Ich bin einverstanden\"}}]");
        assertEquals(1, got.size());
        Consents.Consent c = got.get(0);
        assertEquals("contact", c.id());
        assertEquals("2026-12", c.version());
        assertEquals("Ich bin einverstanden", c.text("de"));
        // A language the tenant wrote nothing for falls back to English.
        assertEquals("I agree", c.text("fr"));
        assertEquals("I agree", c.text(null));
    }

    @Test
    void anEntryThatIsNotWhatThePlatformWritesIsLeftOut() {
        List<Consents.Consent> got = Consents.parse(
            "[{\"id\":\"Bad Id\",\"version\":\"1\",\"text\":{\"en\":\"x\"}},"
                + "{\"id\":\"ok\",\"version\":\"1\",\"text\":{}},"
                + "{\"id\":\"ok\",\"text\":{\"en\":\"x\"}},"
                + "{\"id\":\"kept\",\"version\":\"1\",\"text\":{\"en\":\"x\"}}]");
        assertEquals(1, got.size());
        assertEquals("kept", got.get(0).id());
    }

    @Test
    void nothingReadableIsNoConsent() {
        assertTrue(Consents.parse(null).isEmpty());
        assertTrue(Consents.parse("").isEmpty());
        assertTrue(Consents.parse("{not json").isEmpty());
    }

    @Test
    void theFieldAndTheAttributeAreNamedByTheId() {
        assertEquals("gentian_consent_contact", ConsentsFormActionFactory.field("contact"));
        assertEquals("gentianConsent.contact", ConsentsFormActionFactory.attribute("contact"));
    }
}
