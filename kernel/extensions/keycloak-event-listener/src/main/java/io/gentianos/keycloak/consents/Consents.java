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

import com.fasterxml.jackson.core.type.TypeReference;
import java.io.IOException;
import java.util.ArrayList;
import java.util.List;
import java.util.Map;
import java.util.regex.Pattern;
import org.keycloak.util.JsonSerialization;

/**
 * The consents of a tenant as the composition writes them:
 * {@code [{"id":"contact","version":"1","text":{"en":"...","de":"..."}}]}.
 *
 * <p>Read leniently and kept strictly: an entry whose id or version is not
 * what the platform writes is left out rather than shown, since its id
 * becomes a form field and an attribute name.
 */
public final class Consents {

    private static final Pattern ID = Pattern.compile("^[a-z0-9]([-a-z0-9]{0,30}[a-z0-9])?$");
    private static final Pattern VERSION = Pattern.compile("^[A-Za-z0-9._-]{1,32}$");

    /** One consent: its id, the version of its wording, its text per language. */
    public record Consent(String id, String version, Map<String, String> texts) {

        /**
         * The text in a language, else English, else any: a page in a
         * language the tenant wrote nothing for still shows the consent.
         */
        public String text(String language) {
            if (language != null && texts.containsKey(language)) {
                return texts.get(language);
            }
            if (texts.containsKey("en")) {
                return texts.get("en");
            }
            return texts.values().stream().findFirst().orElse(id);
        }
    }

    private record Raw(String id, String version, Map<String, String> text) {
    }

    private Consents() {
    }

    /** The consents in json; none when it is empty or not readable. */
    public static List<Consent> parse(String json) {
        if (json == null || json.isBlank()) {
            return List.of();
        }
        List<Raw> raw;
        try {
            raw = JsonSerialization.readValue(json, new TypeReference<List<Raw>>() { });
        } catch (IOException e) {
            return List.of();
        }
        List<Consent> out = new ArrayList<>();
        for (Raw r : raw) {
            if (r == null || r.id() == null || r.version() == null || r.text() == null || r.text().isEmpty()) {
                continue;
            }
            if (!ID.matcher(r.id()).matches() || !VERSION.matcher(r.version()).matches()) {
                continue;
            }
            out.add(new Consent(r.id(), r.version(), Map.copyOf(r.text())));
        }
        return out;
    }
}
