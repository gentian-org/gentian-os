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

import com.fasterxml.jackson.core.type.TypeReference;
import java.io.IOException;
import java.util.Locale;
import java.util.Map;
import org.keycloak.Config;
import org.keycloak.authentication.RequiredActionContext;
import org.keycloak.authentication.RequiredActionFactory;
import org.keycloak.authentication.RequiredActionProvider;
import org.keycloak.models.KeycloakSession;
import org.keycloak.models.KeycloakSessionFactory;
import org.keycloak.models.UserModel;
import org.keycloak.util.JsonSerialization;

/**
 * An account that waits to come in, {@code gentian-waiting}.
 *
 * <p>A sign-up tenant that queues or approves (spec.signUp.admission) has
 * the platform put this action on an account that is queued for a seat or
 * pending an administrator's decision, with the account's own page text on
 * it ({@code gentianWaiting}: one text per language, as JSON, with its place
 * and date filled in). Every sign-in stops on that page, and nothing on it
 * lets the person past: the platform takes the action off when the account
 * gets its seat or is approved.
 */
public class WaitingRequiredActionFactory implements RequiredActionProvider, RequiredActionFactory {

    public static final String ID = "gentian-waiting";

    /** The account attribute the page text is read from. */
    public static final String ATTRIBUTE = "gentianWaiting";

    /** What the template reads. */
    public static final String FORM_ATTRIBUTE = "gentianWaitingText";

    @Override
    public void evaluateTriggers(RequiredActionContext context) {
    }

    @Override
    public void requiredActionChallenge(RequiredActionContext context) {
        UserModel user = context.getUser();
        Locale locale = context.getSession().getContext().resolveLocale(user);
        String text = text(user.getFirstAttribute(ATTRIBUTE), locale == null ? null : locale.getLanguage());
        context.challenge(context.form().setAttribute(FORM_ATTRIBUTE, text).createForm("gentian-waiting.ftl"));
    }

    @Override
    public void processAction(RequiredActionContext context) {
        // Nothing the person sends lets them past: the page again.
        requiredActionChallenge(context);
    }

    /** The text of a language from the attribute, else English, else any; "" for none. */
    static String text(String json, String language) {
        if (json == null || json.isBlank()) {
            return "";
        }
        Map<String, String> texts;
        try {
            texts = JsonSerialization.readValue(json, new TypeReference<Map<String, String>>() { });
        } catch (IOException e) {
            return "";
        }
        if (texts == null || texts.isEmpty()) {
            return "";
        }
        if (language != null && texts.containsKey(language)) {
            return texts.get(language);
        }
        if (texts.containsKey("en")) {
            return texts.get("en");
        }
        return texts.values().iterator().next();
    }

    @Override
    public String getDisplayText() {
        return "Gentian: waiting to come in";
    }

    @Override
    public RequiredActionProvider create(KeycloakSession session) {
        return this;
    }

    @Override
    public void init(Config.Scope config) {
    }

    @Override
    public void postInit(KeycloakSessionFactory factory) {
    }

    @Override
    public void close() {
    }

    @Override
    public String getId() {
        return ID;
    }
}
