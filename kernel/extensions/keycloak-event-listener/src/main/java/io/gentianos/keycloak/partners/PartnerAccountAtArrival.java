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

import jakarta.ws.rs.core.Response;
import java.util.List;
import java.util.Map;
import org.keycloak.authentication.AuthenticationFlowContext;
import org.keycloak.authentication.AuthenticationFlowError;
import org.keycloak.authentication.authenticators.broker.AbstractIdpAuthenticator;
import org.keycloak.authentication.authenticators.broker.util.SerializedBrokeredIdentityContext;
import org.keycloak.broker.provider.AbstractIdentityProvider;
import org.keycloak.broker.provider.BrokeredIdentityContext;
import org.keycloak.events.Errors;
import org.keycloak.models.KeycloakSession;
import org.keycloak.models.RealmModel;
import org.keycloak.models.UserModel;
import org.keycloak.services.messages.Messages;

/**
 * The one step of the first-broker-login flow of a partner accepted with
 * {@code accounts: create}: the person's account is made at their first
 * arrival, and they are asked nothing.
 *
 * <p>A partner gives a pairwise subject and no address. Keycloak's own step
 * ({@code idp-create-user-if-unique}) names the account by the address in a
 * realm with sign-up, finds none, and starts the flow again behind the
 * profile form. This step names the account by the provider and the subject
 * ({@link PartnerAccount#username}) and gives it no address and no name: the
 * partner's realm told this realm neither, and the person is not asked.
 *
 * <p>Nothing is linked here. An account of that name exists only if this step
 * made it; a person who arrives under it without being linked to it is
 * refused, so that nobody is signed in to an account by its name alone. A
 * person who has an account in this realm already links their arrival to it
 * themselves, signed in to it ({@code kc_action=idp_link}).
 */
public class PartnerAccountAtArrival extends AbstractIdpAuthenticator {

    @Override
    protected void authenticateImpl(
            AuthenticationFlowContext context,
            SerializedBrokeredIdentityContext serializedCtx,
            BrokeredIdentityContext brokerContext) {
        KeycloakSession session = context.getSession();
        RealmModel realm = context.getRealm();

        String username = PartnerAccount.username(brokerContext.getIdpConfig().getAlias(), brokerContext.getId());
        if (username == null) {
            context.getEvent().error(Errors.INVALID_USER_CREDENTIALS);
            sendFailureChallenge(
                context,
                Response.Status.BAD_REQUEST,
                Errors.INVALID_USER_CREDENTIALS,
                Messages.IDENTITY_PROVIDER_UNEXPECTED_ERROR,
                AuthenticationFlowError.INVALID_USER);
            return;
        }
        if (session.users().getUserByUsername(realm, username) != null) {
            context.getEvent().detail("username", username).error(Errors.FEDERATED_IDENTITY_EXISTS);
            sendFailureChallenge(
                context,
                Response.Status.CONFLICT,
                Errors.FEDERATED_IDENTITY_EXISTS,
                Messages.IDENTITY_PROVIDER_UNEXPECTED_ERROR,
                AuthenticationFlowError.USER_CONFLICT);
            return;
        }

        UserModel user = session.users().addUser(realm, username);
        user.setEnabled(true);
        // What the provider's mappers set for the account, as Keycloak's own
        // step carries it over. An address or a name is not among it: the
        // partner's realm sends neither.
        for (Map.Entry<String, List<String>> attribute : serializedCtx.getAttributes().entrySet()) {
            String key = attribute.getKey();
            if (!UserModel.USERNAME.equalsIgnoreCase(key)
                    && !UserModel.EMAIL.equalsIgnoreCase(key)
                    && !UserModel.FIRST_NAME.equalsIgnoreCase(key)
                    && !UserModel.LAST_NAME.equalsIgnoreCase(key)) {
                user.setAttribute(key, attribute.getValue());
            }
        }

        context.setUser(user);
        context.getAuthenticationSession().setAuthNote(AbstractIdentityProvider.BROKER_REGISTERED_NEW_USER, "true");
        context.success();
    }

    @Override
    protected void actionImpl(
            AuthenticationFlowContext context,
            SerializedBrokeredIdentityContext serializedCtx,
            BrokeredIdentityContext brokerContext) {
        authenticateImpl(context, serializedCtx, brokerContext);
    }

    @Override
    public boolean requiresUser() {
        return false;
    }

    @Override
    public boolean configuredFor(KeycloakSession session, RealmModel realm, UserModel user) {
        return true;
    }
}
