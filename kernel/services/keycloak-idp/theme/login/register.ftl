<#-- The registration page, when a tenant takes sign-ups (spec.signUp.enabled).

     keycloak.v2's register.ftl of the Keycloak the platform runs (26.8.2), with
     two additions: the tenant's consents (gentian-consents), one checkbox each
     with the tenant's text, escaped; and the platform's proof-of-work check
     (gentian-pow-captcha), which puts its challenge on the page for
     js/pow-captcha.js to solve before the form can be sent. The form sits in
     login.ftl's card, which shows the page's message itself, so Keycloak's
     own message block and required-fields note are off. Nothing else is
     changed, so that a newer Keycloak's page can be taken over again by
     taking its file, adding the two blocks and the card. A realm that takes
     no sign-ups never renders this page. -->
<#import "template.ftl" as layout>
<#import "field.ftl" as field>
<#import "user-profile-commons.ftl" as userProfileCommons>
<#import "register-commons.ftl" as registerCommons>
<#import "password-validation.ftl" as validator>
<@layout.registrationLayout displayMessage=false displayRequiredFields=false; section>
<!-- template: register.ftl -->

    <#if section = "header">
        <#if messageHeader??>
            ${msg(messageHeader)}
        <#else>
            ${msg("registerTitle")}
        </#if>
    <#elseif section = "form">
      <div class="gentian-login__card gentian-login__card--form">
        <div class="gentian-login__logo" role="img" aria-label="Gentian"></div>
        <h1 class="gentian-login__title">gentian</h1>
        <p class="gentian-login__subtitle">${msg("gentianRegisterSubtitle")}</p>

        <#if messagesPerField.exists('global') && message?has_content>
          <p class="gentian-login__${(message.type = 'error')?then('error','info')}">
            ${kcSanitize(message.summary)?no_esc}
          </p>
        </#if>

        <form id="kc-register-form" class="${properties.kcFormClass!}" action="${url.registrationAction}" method="post" novalidate="novalidate">
            <@userProfileCommons.userProfileFormFields; callback, attribute>
                <#if callback = "afterField">
                <#-- render password fields just under the username or email (if used as username) -->
                    <#if passwordRequired?? && (attribute.name == 'username' || (attribute.name == 'email' && realm.registrationEmailAsUsername))>
                        <@field.password name="password" required=true label=msg("password") autocomplete="new-password" />
                        <@field.password name="password-confirm" required=true label=msg("passwordConfirm") autocomplete="new-password" />
                    </#if>
                </#if>
            </@userProfileCommons.userProfileFormFields>

            <#if gentianConsents??>
                <#list gentianConsents as consent>
                    <div class="${properties.kcFormGroupClass!} gentian-consent">
                        <div class="${properties.kcInputWrapperClass!}">
                            <input type="checkbox" id="${consent.field}" name="${consent.field}" required
                                   aria-invalid="<#if messagesPerField.existsError(consent.field)>true</#if>"/>
                            <label for="${consent.field}">${consent.text}</label>
                            <#if messagesPerField.existsError(consent.field)>
                                <span class="${properties.kcInputErrorMessageClass!}" aria-live="polite">${kcSanitize(messagesPerField.get(consent.field))?no_esc}</span>
                            </#if>
                        </div>
                    </div>
                </#list>
            </#if>

            <#if gentianPow??>
                <div class="${properties.kcFormGroupClass!}" id="gentian-pow" data-salt="${gentianPow.salt}" data-bits="${gentianPow.bits}">
                    <input type="hidden" id="gentian-pow-answer" name="gentian_pow" value=""/>
                    <p id="gentian-pow-status" class="gentian-pow-status" aria-live="polite" data-done="${msg("gentianPowDone")}">${msg("gentianPowWorking")}</p>
                </div>
            </#if>

            <@registerCommons.termsAcceptance/>

            <#if recaptchaRequired?? && (recaptchaVisible!false)>
                <div class="form-group">
                    <div class="${properties.kcInputWrapperClass!}">
                        <div class="g-recaptcha" data-size="compact" data-sitekey="${recaptchaSiteKey}" data-action="${recaptchaAction}"></div>
                    </div>
                </div>
            </#if>

            <#if recaptchaRequired?? && !(recaptchaVisible!false)>
                <script>
                    function onSubmitRecaptcha(token) {
                        document.getElementById("kc-register-form").requestSubmit();
                    }
                </script>
                <div id="kc-form-buttons" class="${properties.kcFormButtonsClass!}">
                    <button class="${properties.kcButtonClass!} ${properties.kcButtonPrimaryClass!} ${properties.kcButtonBlockClass!} ${properties.kcButtonLargeClass!} g-recaptcha"
                            data-sitekey="${recaptchaSiteKey}" data-callback="onSubmitRecaptcha" data-action="${recaptchaAction}" type="submit" id="kc-submit">
                        ${msg("doRegister")}
                    </button>
                </div>
            <#else>
                <div id="kc-form-buttons" class="${properties.kcFormButtonsClass!}">
                    <input class="${properties.kcButtonClass!} ${properties.kcButtonPrimaryClass!} ${properties.kcButtonBlockClass!} ${properties.kcButtonLargeClass!}" type="submit" value="${msg("doRegister")}"/>
                </div>
            </#if>

            <div class="${properties.kcFormGroupClass!} pf-v5-c-login__main-footer-band">
                <div id="kc-form-options" class="${properties.kcFormOptionsClass!} pf-v5-c-login__main-footer-band-item">
                    <div class="${properties.kcFormOptionsWrapperClass!}">
                        <span><a href="${url.loginUrl}">${msg("backToLogin")}</a></span>
                    </div>
                </div>
            </div>

        </form>
      </div>

        <@validator.templates/>
        <@validator.script field="password"/>
    </#if>
</@layout.registrationLayout>
