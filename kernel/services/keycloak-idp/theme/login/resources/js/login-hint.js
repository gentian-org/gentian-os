/* The address the concierge was given, filled in for the person.
 *
 * The router sends the browser to the workspace's desktop with the address on
 * it as ?login_hint=. The desktop is behind the edge, which starts the
 * sign-in and passes the address it was asked for to this page inside the
 * request's `state` -- so the hint is in this page's own URL, and reading it
 * needs no cookie and nothing stored anywhere.
 *
 * The edge's `state` is its own format and has changed between releases:
 * "url=<address>&nonce=..." or the same fields as base64url JSON. Both are
 * read. One this does not recognise fills nothing, which is the safe way to
 * be wrong. The hint only ever becomes the value of the username field, and
 * only when the person has not typed one.
 *
 * The same way carries kc_idp_hint: a desktop's address with
 * ?kc_idp_hint=<alias> names one of the realm's identity providers, and this
 * page goes to it at once instead of showing the form -- how a security
 * officer reaches the platform through their own tenant's realm, and a
 * platform administrator a tenant that let them in (iam.md 1.1c). A provider
 * the page lists is followed by the link Keycloak rendered for that alias.
 * A provider hidden on the page (the tenant realm's "kernel") has no link,
 * so the page asks Keycloak again with kc_idp_hint on its own authorization
 * address, which Keycloak's redirector takes for a hidden provider too. Once:
 * an address that already carries the hint is not asked again, so an alias
 * the realm does not have ends on the form, as before.
 */
(function () {
  function original(state) {
    if (!state) return "";
    var plain = new URLSearchParams(state).get("url");
    if (plain) return plain;
    try {
      var padded = state.replace(/-/g, "+").replace(/_/g, "/");
      while (padded.length % 4) padded += "=";
      var parsed = JSON.parse(atob(padded));
      return typeof parsed.url === "string" ? parsed.url : "";
    } catch (e) {
      return "";
    }
  }
  function hint() {
    try {
      var url = original(new URLSearchParams(window.location.search).get("state"));
      if (!url) return "";
      var value = new URL(url).searchParams.get("login_hint") || "";
      // A username or an address, nothing longer or stranger.
      return /^[^\s<>"'\\]{1,254}$/.test(value) ? value : "";
    } catch (e) {
      return "";
    }
  }
  function providerHint() {
    try {
      var url = original(new URLSearchParams(window.location.search).get("state"));
      if (!url) return "";
      var alias = new URL(url).searchParams.get("kc_idp_hint") || "";
      // An alias as the platform names them, nothing longer or stranger.
      return /^[a-z0-9]([-a-z0-9]{0,62})?$/.test(alias) ? alias : "";
    } catch (e) {
      return "";
    }
  }
  function follow() {
    var alias = providerHint();
    if (!alias) return false;
    var link = document.getElementById("social-" + alias);
    if (link && link.href) {
      window.location.replace(link.href);
      return true;
    }
    return askWithHint(alias);
  }
  function askWithHint(alias) {
    var here = new URL(window.location.href);
    if (!/\/protocol\/openid-connect\/auth$/.test(here.pathname)) return false;
    if (here.searchParams.has("kc_idp_hint")) return false;
    // Appended to the address as it stands, so the edge's parameters reach
    // Keycloak exactly as the edge wrote them.
    var href = window.location.href;
    window.location.replace(href + (href.indexOf("?") < 0 ? "?" : "&") + "kc_idp_hint=" + encodeURIComponent(alias));
    return true;
  }
  function fill() {
    if (follow()) return;
    var value = hint();
    var field = document.getElementById("username");
    if (!value || !field || field.value) return;
    field.value = value;
    var password = document.getElementById("password");
    if (password) password.focus();
  }
  if (document.readyState === "loading") {
    document.addEventListener("DOMContentLoaded", fill);
  } else {
    fill();
  }
})();
