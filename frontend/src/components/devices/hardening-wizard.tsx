"use client";

import { useEffect, useId, useState } from "react";
import { Check, CircleCheck, CircleX, Copy, Eye, EyeOff, RefreshCw, ShieldCheck } from "lucide-react";
import { toast } from "sonner";
import { Button } from "@/components/ui/button";
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle, DialogTrigger } from "@/components/ui/dialog";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Notice } from "@/components/traffic/notice";
import { copyText } from "@/components/traffic/flows/flow-lib";
import {
  ApiError,
  api,
  type Device,
  type DeviceHardening,
  type HardeningLoginTest,
  type HardeningPlan,
  type HardeningStep,
} from "@/lib/api";
import { isFingerprint, normalizeFingerprint } from "@/lib/device-tls";
import { fillPassword, generatePassword, maskPassword, plainPassword } from "@/lib/hardening";

// The hardening wizard: a device's own read-only NMS account over API-TLS
// with a pinned certificate. The NMS shows the commands and the operator
// runs them on the device; from here only the new login is tried, and the
// device is switched to it once that passed.

// StepCommands shows a step's commands — the password masked unless asked
// for — and copies them with the password in.
function StepCommands({
  title,
  commands,
  plan,
  password,
  reveal,
}: {
  title: string;
  commands: string[];
  plan: HardeningPlan;
  password: string;
  reveal: boolean;
}) {
  const [copied, setCopied] = useState(false);
  const filled = fillPassword(commands, plan.password_placeholder, password);
  const shown = reveal ? filled : maskPassword(commands, plan.password_placeholder);
  const copy = async () => {
    if (await copyText(filled.join("\n"))) {
      setCopied(true);
      setTimeout(() => setCopied(false), 1500);
    } else toast.error("Copy failed — select the text instead");
  };
  return (
    <div className="mt-1.5 min-w-0">
      <div className="flex justify-end">
        <Button size="xs" variant="ghost" onClick={copy} aria-label={`Copy the commands of: ${title}`}>
          {copied ? <Check /> : <Copy />}
          {copied ? "Copied" : "Copy"}
        </Button>
      </div>
      <pre className="overflow-x-auto rounded-md border bg-muted/40 px-3 py-2 font-mono text-[11px] leading-relaxed whitespace-pre">
        {shown.join("\n")}
      </pre>
    </div>
  );
}

function Steps({
  steps,
  plan,
  password,
  reveal,
  start = 1,
}: {
  steps: HardeningStep[];
  plan: HardeningPlan;
  password: string;
  reveal: boolean;
  start?: number;
}) {
  return (
    <ol className="space-y-2">
      {steps.map((s, i) => (
        <li key={s.title} className="min-w-0 rounded-md border px-3 py-2 text-xs">
          <p className="font-medium">
            <span className="mr-1.5 font-mono">{start + i}.</span>
            {s.title}
            {s.read_only && (
              <span className="ml-2 rounded-full border px-1.5 text-[10px] font-normal text-muted-foreground">read-only check</span>
            )}
            {s.optional && (
              <span className="ml-2 rounded-full border px-1.5 text-[10px] font-normal text-muted-foreground">only if needed</span>
            )}
          </p>
          <p className="mt-1 leading-relaxed text-muted-foreground">{s.text}</p>
          {s.commands.length > 0 && (
            <StepCommands title={s.title} commands={s.commands} plan={plan} password={password} reveal={reveal} />
          )}
        </li>
      ))}
    </ol>
  );
}

// What the test found, check by check.
function TestResult({ result }: { result: HardeningLoginTest }) {
  return (
    <div className="space-y-2">
      <Notice kind={result.ok ? "info" : "error"}>{result.message}</Notice>
      {result.checks.length > 0 && (
        <ul className="space-y-1 text-xs">
          {result.checks.map((c) => (
            <li key={c.key} className="flex items-start gap-2">
              {c.passed ? (
                <CircleCheck aria-label="passed" className="mt-px h-3.5 w-3.5 shrink-0 text-emerald-600 dark:text-emerald-400" />
              ) : (
                <CircleX aria-label="failed" className="mt-px h-3.5 w-3.5 shrink-0 text-red-600 dark:text-red-400" />
              )}
              <span className="min-w-0">
                <code className="font-mono text-[11px]">{c.command}</code>
                <span className="text-muted-foreground"> — {c.must_be_denied ? "refused, as it must be for a read-only account" : c.what}</span>
                {c.detail && <span className="block text-red-700 dark:text-red-400">{c.detail}</span>}
              </span>
            </li>
          ))}
        </ul>
      )}
    </div>
  );
}

export function HardeningDialog({ device, token, onSwitched }: { device: Device; token: string; onSwitched: () => void }) {
  const id = useId();
  const [open, setOpen] = useState(false);
  const [data, setData] = useState<DeviceHardening | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [password, setPassword] = useState("");
  const [reveal, setReveal] = useState(false);
  const [pin, setPin] = useState("");
  const [testing, setTesting] = useState(false);
  const [test, setTest] = useState<HardeningLoginTest | null>(null);
  // What the last passed test was run with: the switch is offered for
  // exactly that password and fingerprint.
  const [passedWith, setPassedWith] = useState("");
  const [switching, setSwitching] = useState(false);
  const [switched, setSwitched] = useState(false);

  useEffect(() => {
    if (!open) return;
    let alive = true;
    api.devices
      .hardening(token, device.id)
      .then((d) => {
        if (alive) setData(d);
      })
      .catch((e) => {
        if (alive) setError(e instanceof Error ? e.message : "Could not load the plan");
      });
    return () => {
      alive = false;
    };
  }, [open, token, device.id]);

  const change = (next: boolean) => {
    // A new plan and a new password each time; nothing typed or generated
    // outlives the dialog.
    setData(null);
    setError(null);
    setPassword(next ? generatePassword() : "");
    setReveal(false);
    setPin("");
    setTest(null);
    setPassedWith("");
    setSwitched(false);
    setOpen(next);
  };

  const plan = data?.plan;
  const fingerprint = normalizeFingerprint(pin);
  const pinValid = isFingerprint(pin);
  const passwordValid = plainPassword(password);
  const signature = `${password}|${fingerprint}`;
  const canSwitch = !!plan && !!test?.ok && passedWith === signature && !switched;

  const runTest = async () => {
    if (!plan) return;
    setTesting(true);
    setTest(null);
    setPassedWith("");
    try {
      const res = await api.devices.testHardenedLogin(token, device.id, {
        username: plan.login.username,
        password,
        port: plan.login.port,
        pin_cert_sha256: fingerprint,
      });
      setTest(res);
      if (res.ok) setPassedWith(signature);
    } catch (e) {
      const wait = e instanceof ApiError && e.status === 429;
      toast.error(e instanceof Error ? e.message : "The test could not be run", { duration: wait ? 10_000 : undefined });
    } finally {
      setTesting(false);
    }
  };

  const doSwitch = async () => {
    if (!plan || !canSwitch) return;
    setSwitching(true);
    try {
      await api.devices.update(token, device.id, {
        username: plan.login.username,
        password,
        use_tls: plan.login.use_tls,
        pin_cert_sha256: fingerprint,
        api_port: plan.login.port,
      });
      setSwitched(true);
      toast.success(`${data?.identity ?? "The device"} is now polled as ${plan.login.username} over API-TLS`);
      onSwitched();
    } catch (e) {
      toast.error(e instanceof Error ? e.message : "The device could not be switched");
    } finally {
      setSwitching(false);
    }
  };

  const name = data?.identity ?? device.identity ?? device.address;
  return (
    <Dialog open={open} onOpenChange={change}>
      <DialogTrigger render={<Button variant="outline" aria-label="Give this device its own NMS login" />}>
        <ShieldCheck className="h-4 w-4 sm:mr-1" />
        <span className="hidden sm:inline">Harden</span>
      </DialogTrigger>
      <DialogContent className="max-h-[90dvh] overflow-y-auto sm:max-w-3xl">
        <DialogHeader>
          <DialogTitle>Give {name} its own NMS login</DialogTitle>
          <DialogDescription>
            A read-only account of its own, over API-TLS with a certificate the NMS pins. The NMS only shows the commands: you
            run them on the device. From here the new login is tried, and the device switched to it once that passed.
          </DialogDescription>
        </DialogHeader>

        {error && !data && <Notice kind="error">Could not load the plan: {error}</Notice>}
        {!data && !error && <div className="h-40 animate-pulse rounded-md bg-muted" />}

        {plan?.state === "done" && (
          <Notice>
            This device is already polled as <span className="font-mono">{data?.current.username}</span> over API-TLS with a pinned
            certificate. There is nothing left to do.
          </Notice>
        )}

        {plan?.state === "blocked" && (
          <div className="space-y-2">
            {plan.blockers.map((b) => (
              <Notice key={b} kind="error">
                {b}
              </Notice>
            ))}
          </div>
        )}

        {plan?.state === "todo" && (
          <div className="min-w-0 space-y-5">
            <div className="space-y-2">
              <Notice>
                Account <span className="font-mono">{plan.account}</span>:{" "}
                {plan.account === "nms-probe"
                  ? "may log in through the API, read, and run tests"
                  : "may log in through the API and read — nothing else"}
                . Admitted from <span className="font-mono">{plan.sources.join(", ")}</span> only, as is API-TLS on port{" "}
                {plan.login.port}.
              </Notice>
              {plan.warnings.map((w) => (
                <Notice key={w} kind="warn">
                  {w}
                </Notice>
              ))}
            </div>

            <section className="space-y-2">
              <h3 className="text-sm font-semibold">1 · On the device</h3>
              <div className="space-y-1.5 rounded-md border px-3 py-2">
                <Label htmlFor={`${id}-password`} className="text-xs">
                  Password for {plan.account}
                </Label>
                <div className="flex items-center gap-2">
                  <Input
                    id={`${id}-password`}
                    type={reveal ? "text" : "password"}
                    value={password}
                    onChange={(e) => {
                      setPassword(e.target.value);
                      setTest(null);
                    }}
                    spellCheck={false}
                    autoComplete="off"
                    disabled={switched}
                    className="font-mono text-xs"
                    aria-invalid={!passwordValid || undefined}
                    aria-describedby={`${id}-password-hint`}
                  />
                  <Button size="sm" variant="outline" onClick={() => setReveal((r) => !r)} aria-label={reveal ? "Hide the password" : "Show the password"}>
                    {reveal ? <EyeOff /> : <Eye />}
                  </Button>
                  <Button
                    size="sm"
                    variant="outline"
                    disabled={switched}
                    onClick={() => {
                      setPassword(generatePassword());
                      setTest(null);
                    }}
                    aria-label="Make a new password"
                  >
                    <RefreshCw />
                  </Button>
                </div>
                <p id={`${id}-password-hint`} className="text-[11px] text-muted-foreground">
                  Made in this browser and put into the commands when you copy them. The NMS stores it only when you switch the
                  device over, and it cannot be shown again after this dialog is closed.
                </p>
                {!passwordValid && (
                  <p role="alert" className="text-[11px] text-red-700 dark:text-red-400">
                    12 to 128 letters, digits, dots, hyphens or underscores: anything else would need quoting in the command.
                  </p>
                )}
              </div>
              <Steps steps={plan.prepare} plan={plan} password={password} reveal={reveal} />
            </section>

            <section className="space-y-2">
              <h3 className="text-sm font-semibold">2 · Test the new login, then switch</h3>
              <div className="space-y-1.5">
                <Label htmlFor={`${id}-pin`} className="text-xs">
                  Certificate fingerprint the device printed
                </Label>
                <Input
                  id={`${id}-pin`}
                  value={pin}
                  onChange={(e) => {
                    setPin(e.target.value);
                    setTest(null);
                  }}
                  spellCheck={false}
                  autoComplete="off"
                  autoCapitalize="off"
                  disabled={switched}
                  placeholder="64 hex digits — colons and upper case are fine"
                  className="font-mono text-xs"
                  aria-invalid={(pin.trim() !== "" && !pinValid) || undefined}
                />
                <p className="text-[11px] text-muted-foreground">
                  Copy it from the device&apos;s own terminal. The NMS sends the password only to a device that presents this
                  certificate.
                </p>
              </div>
              <div className="flex flex-wrap items-center gap-2">
                <Button variant="outline" onClick={runTest} disabled={testing || switched || !pinValid || !passwordValid}>
                  {testing ? "Testing…" : "Test the new login"}
                </Button>
                <Button onClick={doSwitch} disabled={!canSwitch || switching}>
                  {switching ? "Switching…" : `Switch ${name} to ${plan.login.username}`}
                </Button>
                {!canSwitch && !switched && (
                  <span className="text-[11px] text-muted-foreground">The switch is offered once the test has passed.</span>
                )}
              </div>
              {test && <TestResult result={test} />}
              {switched && (
                <Notice>
                  Switched. The NMS drops its old session and logs in as {plan.login.username}
                  {" "}
                  over API-TLS at its next read. Watch the device&apos;s status and its CPU &amp; NMS load tab for half an hour
                  before the next step.
                </Notice>
              )}
            </section>

            <section className="space-y-2">
              <h3 className="text-sm font-semibold">3 · After half an hour without a gap</h3>
              <Steps steps={plan.tighten} plan={plan} password={password} reveal={reveal} />
            </section>

            <details className="rounded-md border px-3 py-2">
              <summary className="cursor-pointer text-sm font-semibold">The way back</summary>
              <div className="mt-2">
                <Steps steps={plan.rollback} plan={plan} password={password} reveal={reveal} />
              </div>
            </details>
          </div>
        )}
      </DialogContent>
    </Dialog>
  );
}
