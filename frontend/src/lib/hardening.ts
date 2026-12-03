// The hardening wizard's browser side. The password of a device's new
// account is made here and never leaves the browser until the device is
// switched to it: the server builds the plan with a placeholder.

const ALPHABET = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789";

export const PASSWORD_LENGTH = 24;

// generatePassword: letters and digits only, so that it needs no quoting in
// a RouterOS command, drawn without modulo bias from the browser's CSPRNG.
export function generatePassword(length = PASSWORD_LENGTH): string {
  const limit = 256 - (256 % ALPHABET.length); // reject the bytes that would favour the first letters
  let out = "";
  const buf = new Uint8Array(length * 2);
  while (out.length < length) {
    crypto.getRandomValues(buf);
    for (const b of buf) {
      if (b < limit && out.length < length) out += ALPHABET[b % ALPHABET.length];
    }
  }
  return out;
}

// A password that can stand in a RouterOS command as it is. One typed by
// hand must be of this kind too: quoting rules are not something to get
// wrong in a command that sets a password.
export function plainPassword(p: string): boolean {
  return /^[A-Za-z0-9._-]{12,128}$/.test(p);
}

// fillPassword puts the password in place of the plan's placeholder.
export function fillPassword(commands: string[], placeholder: string, password: string): string[] {
  return commands.map((c) => c.replaceAll(placeholder, password));
}

// maskPassword shows the commands without the password, for the screen.
export function maskPassword(commands: string[], placeholder: string): string[] {
  return commands.map((c) => c.replaceAll(placeholder, "••••••••"));
}
