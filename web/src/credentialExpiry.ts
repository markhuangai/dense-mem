export function credentialExpiryInput(value: string): string | undefined {
  if (!value) return undefined;
  const expiry = new Date(`${value}Z`);
  if (!Number.isFinite(expiry.getTime()) || expiry.toISOString().slice(0, 16) !== value.slice(0, 16)) {
    throw new Error("Enter a valid expiration date and time in UTC.");
  }
  if (expiry.getTime() <= Date.now()) {
    throw new Error("Expiration must be in the future (UTC).");
  }
  return expiry.toISOString();
}

export function formatCredentialExpiry(value: string | null): string {
  return value ? new Date(value).toISOString().replace("T", " ").replace(/\.000Z$/, " UTC").replace(/Z$/, " UTC") : "Never";
}
