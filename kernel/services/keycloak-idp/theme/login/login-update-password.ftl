<#-- The page that sets a password: an invitation's, an activation's, a reset
     an administrator sent, and the link a component is handed for an account
     it made (spec.accountCommissioners).

     keycloak.v2's login-update-password.ftl of the Keycloak the platform runs
     (26.8.2), with one addition: the account's login is shown above the
     password fields, read only, the way keycloak.v2 shows it on the sign-in
     page. Keycloak's page carries no address, and a person who follows a
     link someone else handed them should see which account the password is
     for, and be unable to change it. The field also lets a password manager
     store the password under the right login. Nothing else is changed, so
     that a newer Keycloak's page can be taken over again by taking its file
     and adding the block. -->
<#import "template.ftl" as layout>
<#import "password-commons.ftl" as passwordCommons>
<#import "field.ftl" as field>
<#import "buttons.ftl" as buttons>
<#import "password-validation.ftl" as validator>
<@layout.registrationLayout displayMessage=!messagesPerField.existsError('password','password-confirm'); section>
<!-- template: login-update-password.ftl -->
    <#if section = "header">
        ${msg("updatePasswordTitle")}
    <#elseif section = "form">
        <form id="kc-passwd-update-form" class="${properties.kcFormClass!}" onsubmit="login.disabled = true; return true;" action="${url.loginAction}" method="post" novalidate="novalidate">
            <#if username?has_content>
                <#assign accountLabel>
                    <#if !realm.loginWithEmailAllowed>${msg("username")}<#elseif !realm.registrationEmailAsUsername>${msg("usernameOrEmail")}<#else>${msg("email")}</#if>
                </#assign>
                <@field.group name="username" label=accountLabel>
                    <span class="${properties.kcInputClass!} ${properties.kcFormReadOnlyClass!}">
                        <input id="username" name="username" type="text" value="${username}" autocomplete="username" readonly>
                    </span>
                </@field.group>
            </#if>
            <@field.password name="password-new" label=msg("passwordNew") fieldName="password" autocomplete="new-password" autofocus=true />
            <@field.password name="password-confirm" label=msg("passwordConfirm") autocomplete="new-password" />

            <div class="${properties.kcFormGroupClass!}">
                <@passwordCommons.logoutOtherSessions/>
            </div>

            <@buttons.actionGroup horizontal=true>
                <#if isAppInitiatedAction??>
                    <@buttons.button id="kc-submit" name="login" label="doSubmit"/>
                    <@buttons.button id="kc-cancel" label="doCancel" name="cancel-aia" type="secondary"/>
                <#else>
                    <@buttons.button id="kc-submit" name="login" label="doSubmit"/>
                </#if>
            </@buttons.actionGroup>
        </form>

        <@validator.templates/>
        <@validator.script field="password-new"/>
    </#if>
</@layout.registrationLayout>
