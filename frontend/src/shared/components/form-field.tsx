import type { ComponentProps, ReactNode } from "react";
import { Label } from "@/shared/components/ui/label";
import { cn } from "@/shared/lib/utils";

export function RequiredMark() {
  return (
    <span className="text-destructive" aria-hidden="true">
      *
    </span>
  );
}

export function RequiredLabel({
  children,
  required = true,
  ...props
}: ComponentProps<typeof Label> & { required?: boolean }) {
  if (!required) {
    return <Label {...props}>{children}</Label>;
  }
  return (
    <span className="inline-flex items-center gap-1.5">
      <Label {...props}>{children}</Label>
      <RequiredMark />
    </span>
  );
}

export function FieldError({
  message,
  testId,
  className,
}: {
  message: string | null | undefined;
  testId?: string;
  className?: string;
}): ReactNode {
  if (message == null || message === "") return null;
  return (
    <p role="alert" className={cn("text-destructive text-xs", className)} data-testid={testId}>
      {message}
    </p>
  );
}
