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

import jakarta.ws.rs.core.MultivaluedMap;
import java.time.Instant;
import java.time.temporal.ChronoUnit;
import java.util.ArrayList;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Locale;
import java.util.Map;
import org.keycloak.Config;
import org.keycloak.authentication.FormAction;
import org.keycloak.authentication.FormActionFactory;
import org.keycloak.authentication.FormContext;
import org.keycloak.authentication.ValidationContext;
import org.keycloak.events.Errors;
import org.keycloak.forms.login.LoginFormsProvider;
import org.keycloak.models.AuthenticationExecutionModel;
import org.keycloak.models.AuthenticatorConfigModel;
import org.keycloak.models.KeycloakSession;
import org.keycloak.models.KeycloakSessionFactory;
import org.keycloak.models.RealmModel;
import org.keycloak.models.UserModel;
import org.keycloak.models.utils.FormMessage;
import org.keycloak.provider.ProviderConfigProperty;

/**
 * The consents a person gives to register, {@code gentian-consents}.
 *
 * <p>The tenant names them (spec.signUp.consents); the composition writes
 * them into this execution's config as JSON ({@link Consents}). The page
 * shows each as a checkbox with the tenant's text in the page's language,
 * the form is refused unless every one is ticked, and the account records
 * each as {@code gentianConsent.<id>} = {@code <version>@<time>}: what was
 * agreed to, in which wording, and when. The platform carries no text of its
 * own: a tenant that names no consent asks for none.
 */
public class ConsentsFormActionFactory implements FormAction, FormActionFactory {

    public static final String ID = "gentian-consents";

    /** The execution config key the consents arrive in. */
    public static final String CONFIG = "consents";

    /** What the template reads: a list of {@code id}, {@code field}, {@code text}. */
    public static final String ATTRIBUTE = "gentianConsents";

    /** The message key a missing tick is answered with. */
    public static final String MISSING = "gentianConsentMissing";

    /** The form field of a consent: {@code gentian_consent_<id>}. */
    public static String field(String id) {
        return "gentian_consent_" + id;
    }

    /** The account attribute of a consent. */
    public static String attribute(String id) {
        return "gentianConsent." + id;
    }

    private static final AuthenticationExecutionModel.Requirement[] REQUIREMENT_CHOICES = {
        AuthenticationExecutionModel.Requirement.REQUIRED,
        AuthenticationExecutionModel.Requirement.DISABLED
    };

    private static List<Consents.Consent> consents(AuthenticatorConfigModel config) {
        if (config == null || config.getConfig() == null) {
            return List.of();
        }
        return Consents.parse(config.getConfig().get(CONFIG));
    }

    @Override
    public void buildPage(FormContext context, LoginFormsProvider form) {
        Locale locale = context.getSession().getContext().resolveLocale(null);
        List<Map<String, String>> shown = new ArrayList<>();
        for (Consents.Consent c : consents(context.getAuthenticatorConfig())) {
            Map<String, String> m = new LinkedHashMap<>();
            m.put("id", c.id());
            m.put("field", field(c.id()));
            m.put("text", c.text(locale == null ? null : locale.getLanguage()));
            shown.add(m);
        }
        form.setAttribute(ATTRIBUTE, shown);
    }

    @Override
    public void validate(ValidationContext context) {
        MultivaluedMap<String, String> formData = context.getHttpRequest().getDecodedFormParameters();
        List<FormMessage> errors = new ArrayList<>();
        for (Consents.Consent c : consents(context.getAuthenticatorConfig())) {
            if (!"on".equals(formData.getFirst(field(c.id())))) {
                errors.add(new FormMessage(field(c.id()), MISSING));
            }
        }
        if (errors.isEmpty()) {
            context.success();
            return;
        }
        context.error(Errors.INVALID_REGISTRATION);
        context.validationError(formData, errors);
    }

    @Override
    public void success(FormContext context) {
        UserModel user = context.getUser();
        if (user == null) {
            return;
        }
        String at = Instant.now().truncatedTo(ChronoUnit.SECONDS).toString();
        for (Consents.Consent c : consents(context.getAuthenticatorConfig())) {
            user.setSingleAttribute(attribute(c.id()), c.version() + "@" + at);
        }
    }

    @Override
    public boolean requiresUser() {
        return false;
    }

    @Override
    public boolean configuredFor(KeycloakSession session, RealmModel realm, UserModel user) {
        return true;
    }

    @Override
    public void setRequiredActions(KeycloakSession session, RealmModel realm, UserModel user) {
    }

    @Override
    public String getDisplayType() {
        return "Gentian consents";
    }

    @Override
    public String getReferenceCategory() {
        return "consents";
    }

    @Override
    public boolean isConfigurable() {
        return true;
    }

    @Override
    public AuthenticationExecutionModel.Requirement[] getRequirementChoices() {
        return REQUIREMENT_CHOICES;
    }

    @Override
    public boolean isUserSetupAllowed() {
        return false;
    }

    @Override
    public String getHelpText() {
        return "Checkboxes the person must tick to register, with the tenant's texts; "
            + "the account records each consent's version and time.";
    }

    @Override
    public List<ProviderConfigProperty> getConfigProperties() {
        ProviderConfigProperty p = new ProviderConfigProperty();
        p.setName(CONFIG);
        p.setLabel("Consents");
        p.setType(ProviderConfigProperty.TEXT_TYPE);
        p.setHelpText("JSON: [{\"id\":..., \"version\":..., \"text\":{\"en\":...}}], written by the platform.");
        return List.of(p);
    }

    @Override
    public FormAction create(KeycloakSession session) {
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
