import { Button } from "@guild/ui/components/button";
import { DropdownMenuItem, DropdownMenuTrigger } from "@guild/ui/components/dropdown-menu";
import { Icon } from "@guild/ui/components/icon";
import { Add01Icon, Attachment01Icon } from "@hugeicons/core-free-icons";

export function ComposerAddTrigger({ label, disabled }: { label: string; disabled?: boolean }) {
  return (
    <DropdownMenuTrigger asChild>
      <Button
        type="button"
        size="icon"
        variant="ghost"
        className="size-8 shrink-0 rounded-full text-foreground/85 hover:bg-foreground/10 hover:text-foreground pointer-coarse:size-10"
        disabled={disabled}
        title={label}
        aria-label={label}
      >
        <Icon icon={Add01Icon} className="size-4" />
      </Button>
    </DropdownMenuTrigger>
  );
}

export function AttachFilesItem({ onSelect }: { onSelect: () => void }) {
  return (
    <DropdownMenuItem onSelect={onSelect}>
      <Icon icon={Attachment01Icon} aria-hidden="true" />
      <span className="text-sm text-foreground">Attach files</span>
    </DropdownMenuItem>
  );
}
