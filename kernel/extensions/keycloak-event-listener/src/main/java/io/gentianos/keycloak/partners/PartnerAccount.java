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

/**
 * The name of an account a partner's person is given at their first arrival:
 * the provider they came through and who they are there, and nothing else.
 */
public final class PartnerAccount {

    /** Keycloak's own limit on a user name. */
    static final int MAX = 255;

    private PartnerAccount() {
    }

    /**
     * {@code <provider alias>.<subject at the provider>}, in lower case as
     * Keycloak keeps user names. Null where either is missing, or where the
     * name would not be one Keycloak takes: no account is made under a name
     * that had to be cut or altered, because two people could then share it.
     */
    public static String username(String providerAlias, String subject) {
        if (providerAlias == null || subject == null) {
            return null;
        }
        String alias = providerAlias.trim();
        String who = subject.trim();
        if (alias.isEmpty() || who.isEmpty()) {
            return null;
        }
        String name = (alias + "." + who).toLowerCase(java.util.Locale.ROOT);
        if (name.length() > MAX || !name.chars().allMatch(PartnerAccount::allowed)) {
            return null;
        }
        return name;
    }

    private static boolean allowed(int c) {
        return (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '.' || c == '-' || c == '_';
    }
}
