<#-- The page an account that waits to come in stops on at every sign-in
     (the required action gentian-waiting): queued for a seat, or pending an
     administrator's approval. The text is the account's own, written by the
     platform with its place and date filled in; nothing here lets the
     person past. -->
<#import "template.ftl" as layout>
<@layout.registrationLayout displayMessage=false; section>
    <#if section = "header">
        ${msg("gentianWaitingTitle")}
    <#elseif section = "form">
        <div id="gentian-waiting" class="${properties.kcFormGroupClass!}">
            <p class="instruction">${gentianWaitingText!""}</p>
        </div>
        <div class="${properties.kcFormGroupClass!}">
            <a href="${url.loginRestartFlowUrl}">${msg("backToLogin")}</a>
        </div>
    </#if>
</@layout.registrationLayout>
