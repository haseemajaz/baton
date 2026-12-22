// WebAuthn glue between the server's JSON (go-webauthn, base64url binary fields) and the
// browser's navigator.credentials API.

import type { WebAuthnCredentialJSON, WebAuthnOptionsJSON } from "./api";

export function b64uToBytes(s: string): ArrayBuffer {
  const pad = "=".repeat((4 - (s.length % 4)) % 4);
  const bin = atob((s + pad).replace(/-/g, "+").replace(/_/g, "/"));
  const out = new Uint8Array(bin.length);
  for (let i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i);
  return out.buffer;
}

export function bytesToB64u(buf: ArrayBuffer | ArrayBufferView): string {
  const u8 = buf instanceof ArrayBuffer ? new Uint8Array(buf) : new Uint8Array(buf.buffer, buf.byteOffset, buf.byteLength);
  let bin = "";
  for (const b of u8) bin += String.fromCharCode(b);
  return btoa(bin).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
}

export function passkeysSupported(): boolean {
  return typeof window !== "undefined" && "PublicKeyCredential" in window && !!navigator.credentials;
}

interface DescriptorJSON {
  id: string;
  type: string;
  transports?: string[];
}

function descriptors(list: unknown): PublicKeyCredentialDescriptor[] | undefined {
  if (!Array.isArray(list)) return undefined;
  return (list as DescriptorJSON[]).map((d) => ({
    ...d,
    id: b64uToBytes(d.id),
    type: "public-key",
    transports: d.transports as AuthenticatorTransport[] | undefined,
  }));
}

/** Accept both {publicKey: {...}} and the bare options object. */
function inner(o: WebAuthnOptionsJSON | Record<string, unknown>): Record<string, unknown> {
  const pk = (o as WebAuthnOptionsJSON).publicKey;
  return pk && typeof pk === "object" ? pk : (o as Record<string, unknown>);
}

export function toRequestOptions(o: WebAuthnOptionsJSON): PublicKeyCredentialRequestOptions {
  const pk = inner(o);
  return {
    ...(pk as unknown as PublicKeyCredentialRequestOptions),
    challenge: b64uToBytes(String(pk.challenge)),
    allowCredentials: descriptors(pk.allowCredentials),
  };
}

export function toCreationOptions(o: WebAuthnOptionsJSON): PublicKeyCredentialCreationOptions {
  const pk = inner(o);
  const user = pk.user as { id: string; name: string; displayName: string };
  return {
    ...(pk as unknown as PublicKeyCredentialCreationOptions),
    challenge: b64uToBytes(String(pk.challenge)),
    user: { ...user, id: b64uToBytes(user.id) },
    excludeCredentials: descriptors(pk.excludeCredentials),
  };
}

export function serializeAssertion(c: PublicKeyCredential): WebAuthnCredentialJSON {
  const r = c.response as AuthenticatorAssertionResponse;
  return {
    id: c.id,
    rawId: bytesToB64u(c.rawId),
    type: c.type,
    authenticatorAttachment: c.authenticatorAttachment ?? undefined,
    clientExtensionResults: c.getClientExtensionResults?.() ?? {},
    response: {
      authenticatorData: bytesToB64u(r.authenticatorData),
      clientDataJSON: bytesToB64u(r.clientDataJSON),
      signature: bytesToB64u(r.signature),
      userHandle: r.userHandle ? bytesToB64u(r.userHandle) : undefined,
    },
  };
}

export function serializeAttestation(c: PublicKeyCredential): WebAuthnCredentialJSON {
  const r = c.response as AuthenticatorAttestationResponse;
  return {
    id: c.id,
    rawId: bytesToB64u(c.rawId),
    type: c.type,
    authenticatorAttachment: c.authenticatorAttachment ?? undefined,
    clientExtensionResults: c.getClientExtensionResults?.() ?? {},
    response: {
      attestationObject: bytesToB64u(r.attestationObject),
      clientDataJSON: bytesToB64u(r.clientDataJSON),
      transports: r.getTransports?.() ?? [],
    },
  };
}

/** Ask for an assertion. Resolves null when the user dismissed the browser prompt. */
export async function getAssertion(opts: WebAuthnOptionsJSON): Promise<WebAuthnCredentialJSON | null> {
  try {
    const cred = (await navigator.credentials.get({ publicKey: toRequestOptions(opts) })) as PublicKeyCredential | null;
    return cred ? serializeAssertion(cred) : null;
  } catch (e) {
    if (e instanceof DOMException && (e.name === "NotAllowedError" || e.name === "AbortError")) return null;
    throw e;
  }
}

export async function createPasskey(opts: WebAuthnOptionsJSON): Promise<WebAuthnCredentialJSON | null> {
  try {
    const cred = (await navigator.credentials.create({ publicKey: toCreationOptions(opts) })) as PublicKeyCredential | null;
    return cred ? serializeAttestation(cred) : null;
  } catch (e) {
    if (e instanceof DOMException && (e.name === "NotAllowedError" || e.name === "AbortError")) return null;
    throw e;
  }
}
