package org.incusops.keycloak;

import java.io.IOException;
import java.net.URI;
import java.net.URLEncoder;
import java.net.http.HttpClient;
import java.net.http.HttpRequest;
import java.net.http.HttpResponse;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.nio.file.Path;
import java.security.GeneralSecurityException;
import java.security.KeyFactory;
import java.security.Signature;
import java.security.spec.PKCS8EncodedKeySpec;
import java.time.Duration;
import java.time.Instant;
import java.util.Base64;
import java.util.List;
import java.util.Map;
import org.jboss.logging.Logger;
import org.keycloak.models.ProtocolMapperModel;
import org.keycloak.models.UserSessionModel;
import org.keycloak.protocol.oidc.mappers.AbstractOIDCProtocolMapper;
import org.keycloak.protocol.oidc.mappers.OIDCAccessTokenMapper;
import org.keycloak.provider.ProviderConfigProperty;
import org.keycloak.representations.IDToken;
import org.keycloak.util.JsonSerialization;

public final class WorkspaceAdminMapper extends AbstractOIDCProtocolMapper implements OIDCAccessTokenMapper {
    private static final Logger LOG = Logger.getLogger(WorkspaceAdminMapper.class);
    private static final String GROUP = "workspace.group";
    private static final String CLAIM = "incus_workspace_admin";
    private static final String TOKEN_URL = "https://oauth2.googleapis.com/token";
    private static final String DIRECTORY_URL = "https://admin.googleapis.com/admin/directory/v1/groups/";
    private static final String SCOPE = "https://www.googleapis.com/auth/admin.directory.group.member.readonly";
    private static final Duration TIMEOUT = Duration.ofSeconds(5);
    private static final HttpClient HTTP = HttpClient.newBuilder().connectTimeout(TIMEOUT).build();

    @Override
    public String getId() {
        return "workspace-admin-group";
    }

    @Override
    public String getDisplayType() {
        return "Workspace admin group";
    }

    @Override
    public String getDisplayCategory() {
        return TOKEN_MAPPER_CATEGORY;
    }

    @Override
    public String getHelpText() {
        return "Checks current Google Workspace group membership for each Incus access token.";
    }

    @Override
    public List<ProviderConfigProperty> getConfigProperties() {
        return List.of(
            new ProviderConfigProperty(GROUP, "Workspace group", "Immutable group ID or primary email",
                ProviderConfigProperty.STRING_TYPE, ""),
            new ProviderConfigProperty("access.token.claim", "Add to access token", "Include the membership claim",
                ProviderConfigProperty.BOOLEAN_TYPE, true)
        );
    }

    @Override
    protected void setClaim(IDToken token, ProtocolMapperModel mapper, UserSessionModel session) {
        var user = session.getUser();
        var group = mapper.getConfig().get(GROUP);
        token.getOtherClaims().put(CLAIM, false);
        if (!user.isEmailVerified() || user.getEmail() == null || group == null || group.isBlank()) {
            return;
        }

        try {
            var url = DIRECTORY_URL + encode(group) + "/hasMember/" + encode(user.getEmail());
            var request = HttpRequest.newBuilder(URI.create(url)).timeout(TIMEOUT)
                .header("Authorization", "Bearer " + directoryToken()).build();
            var response = HTTP.send(request, HttpResponse.BodyHandlers.ofString());
            if (response.statusCode() != 200) {
                LOG.warnf("Workspace membership lookup returned HTTP %d", response.statusCode());
                return;
            }
            var body = JsonSerialization.mapper.readTree(response.body());
            token.getOtherClaims().put(CLAIM, body.path("isMember").isBoolean() && body.path("isMember").booleanValue());
        } catch (InterruptedException error) {
            Thread.currentThread().interrupt();
        } catch (IOException | GeneralSecurityException | RuntimeException error) {
            LOG.warnf("Workspace membership lookup failed (%s)", error.getClass().getSimpleName());
        }
    }

    private static String directoryToken() throws IOException, GeneralSecurityException, InterruptedException {
        var credentialsPath = requiredEnvironment("WORKSPACE_DIRECTORY_CREDENTIALS_FILE");
        var credentials = JsonSerialization.mapper.readTree(Files.readString(Path.of(credentialsPath)));
        var now = Instant.now().getEpochSecond();
        var claims = Map.of(
            "iss", credentials.required("client_email").asText(),
            "sub", requiredEnvironment("WORKSPACE_DIRECTORY_DELEGATE"),
            "scope", SCOPE,
            "aud", TOKEN_URL,
            "iat", now,
            "exp", now + 300
        );
        var header = Map.of("alg", "RS256", "typ", "JWT", "kid", credentials.required("private_key_id").asText());
        var assertion = base64(JsonSerialization.writeValueAsBytes(header)) + "."
            + base64(JsonSerialization.writeValueAsBytes(claims));

        var pem = credentials.required("private_key").asText()
            .replace("-----BEGIN PRIVATE KEY-----", "").replace("-----END PRIVATE KEY-----", "");
        var key = KeyFactory.getInstance("RSA").generatePrivate(
            new PKCS8EncodedKeySpec(Base64.getMimeDecoder().decode(pem)));
        var signature = Signature.getInstance("SHA256withRSA");
        signature.initSign(key);
        signature.update(assertion.getBytes(StandardCharsets.US_ASCII));

        var request = HttpRequest.newBuilder(URI.create(TOKEN_URL)).timeout(TIMEOUT)
            .header("Content-Type", "application/x-www-form-urlencoded")
            .POST(HttpRequest.BodyPublishers.ofString(
                "grant_type=urn%3Aietf%3Aparams%3Aoauth%3Agrant-type%3Ajwt-bearer&assertion="
                    + assertion + "." + base64(signature.sign())))
            .build();
        var response = HTTP.send(request, HttpResponse.BodyHandlers.ofString());
        if (response.statusCode() != 200) {
            throw new IOException("Workspace delegated token request failed");
        }
        var body = JsonSerialization.mapper.readTree(response.body());
        return body.required("access_token").asText();
    }

    private static String requiredEnvironment(String name) {
        var value = System.getenv(name);
        if (value == null || value.isBlank()) {
            throw new IllegalStateException("Missing Workspace directory configuration");
        }
        return value;
    }

    private static String base64(byte[] value) {
        return Base64.getUrlEncoder().withoutPadding().encodeToString(value);
    }

    private static String encode(String value) {
        return URLEncoder.encode(value, StandardCharsets.UTF_8).replace("+", "%20");
    }
}
