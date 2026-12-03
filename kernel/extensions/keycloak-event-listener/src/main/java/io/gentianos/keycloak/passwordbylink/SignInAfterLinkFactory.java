/*
 * Copyright The Gentian OS Authors.
 *
 * This Source Code Form is subject to the terms of the Mozilla Public
 * License, v. 2.0. If a copy of the MPL was not distributed with this
 * file, You can obtain one at https://mozilla.org/MPL/2.0/.
 *
 * SPDX-License-Identifier: MPL-2.0
 */
package io.gentianos.keycloak.passwordbylink;

import org.keycloak.Config;
import org.keycloak.authentication.RequiredActionContext;
import org.keycloak.authentication.RequiredActionFactory;
import org.keycloak.authentication.RequiredActionProvider;
import org.keycloak.models.KeycloakSession;
import org.keycloak.models.KeycloakSessionFactory;
import org.keycloak.services.managers.AuthenticationManager;

/**
 * The last step of a sign-up by link, {@code gentian-sign-in-after-link}.
 *
 * <p>A link from the realm's mail opened in a browser other than the one
 * the form was sent from runs its actions -- confirm the address, set the
 * password -- and then Keycloak ends on an "account updated" page with
 * nobody signed in: the action token marks the flow to end after its
 * actions. For an account made with {@link PasswordByLinkFormActionFactory}
 * that is one sign-in too many, since the person has just proved the
 * address and chosen the password. This action, given only to such an
 * account and ordered after the others, takes the mark off, so the flow
 * finishes as a sign-in to the application the person registered from. It
 * runs once and asks nothing.
 *
 * <p>The link the registrar hands a component for an account it made
 * (internal/registrar/accounts.go) names it beside "update password", so
 * that link, too, ends signed in. It is a one-time action: Keycloak takes a
 * link that names it as used once its flow has finished, so the link works
 * once. Without that, a link of Keycloak's own "execute actions" kind works
 * until it expires.
 */
public class SignInAfterLinkFactory implements RequiredActionProvider, RequiredActionFactory {

    public static final String ID = "gentian-sign-in-after-link";

    @Override
    public void evaluateTriggers(RequiredActionContext context) {
    }

    @Override
    public void requiredActionChallenge(RequiredActionContext context) {
        context.getAuthenticationSession().removeAuthNote(AuthenticationManager.END_AFTER_REQUIRED_ACTIONS);
        context.getUser().removeRequiredAction(ID);
        context.success();
    }

    @Override
    public void processAction(RequiredActionContext context) {
        requiredActionChallenge(context);
    }

    @Override
    public boolean isOneTimeAction() {
        return true;
    }

    @Override
    public String getDisplayText() {
        return "Gentian: signed in after the sign-up link";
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
