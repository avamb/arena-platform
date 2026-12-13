const DAY = 86_400_000;

export function countdownLabel(end: number, now: number): string {
  const remaining = end - now;
  if (remaining <= 0) return '';
  if (remaining > 7 * DAY) {
    const date = new Intl.DateTimeFormat('ru', { day: 'numeric', month: 'long' }).format(end);
    return `Акция действует до ${date}`;
  }
  const seconds = Math.ceil(remaining / 1000);
  const days = Math.floor(seconds / 86_400);
  const clock = [Math.floor(seconds / 3600) % 24, Math.floor(seconds / 60) % 60, seconds % 60]
    .map((part) => String(part).padStart(2, '0')).join(':');
  return `До конца акции: ${days ? `${days} д ` : ''}${clock}`;
}
