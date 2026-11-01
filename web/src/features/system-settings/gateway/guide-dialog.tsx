/*
Copyright (C) 2023-2026 QuantumNous

This program is free software: you can redistribute it and/or modify
it under the terms of the GNU Affero General Public License as
published by the Free Software Foundation, either version 3 of the
License, or (at your option) any later version.

This program is distributed in the hope that it will be useful,
but WITHOUT ANY WARRANTY; without even the implied warranty of
MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
GNU Affero General Public License for more details.

You should have received a copy of the GNU Affero General Public License
along with this program. If not, see <https://www.gnu.org/licenses/>.

For commercial licensing, please contact support@quantumnous.com
*/
import { Copy, FileText, X } from 'lucide-react'
import { useEffect } from 'react'
import { useTranslation } from 'react-i18next'
import { toast } from 'sonner'

import { Button } from '@/components/ui/button'
import { Markdown } from '@/components/ui/markdown'

import { GATEWAY_CONFIG_GUIDE } from './config-guide'

type GatewayGuideDialogProps = {
  open: boolean
  onOpenChange: (open: boolean) => void
}

/**
 * Fullscreen markdown reader for the gateway routing config guide.
 * Read-only rendering of the compiled-in guide document, with a copy
 * button so operators can take the text elsewhere to edit.
 */
export function GatewayGuideDialog({
  open,
  onOpenChange,
}: GatewayGuideDialogProps) {
  const { t } = useTranslation()

  useEffect(() => {
    if (!open) return
    const onKey = (e: KeyboardEvent) => {
      if (e.key === 'Escape') onOpenChange(false)
    }
    window.addEventListener('keydown', onKey)
    return () => window.removeEventListener('keydown', onKey)
  }, [open, onOpenChange])

  if (!open) return null

  const handleCopy = async () => {
    try {
      await navigator.clipboard.writeText(GATEWAY_CONFIG_GUIDE)
      toast.success(t('Guide copied to clipboard'))
    } catch {
      toast.error(t('Copy failed'))
    }
  }

  return (
    <div className='bg-background fixed inset-0 z-[60] flex flex-col'>
      <div className='flex items-center justify-between border-b px-4 py-3'>
        <div className='flex items-center gap-2'>
          <FileText className='text-primary size-4' />
          <h2 className='text-base font-semibold'>
            {t('Gateway Config Guide')}
          </h2>
        </div>
        <div className='flex items-center gap-2'>
          <Button variant='outline' size='sm' onClick={handleCopy}>
            <Copy className='size-4' />
            {t('Copy')}
          </Button>
          <Button
            variant='ghost'
            size='sm'
            onClick={() => onOpenChange(false)}
            title={t('Close')}
          >
            <X className='size-4' />
          </Button>
        </div>
      </div>
      <div className='flex-1 overflow-auto px-6 py-4'>
        <div className='mx-auto max-w-4xl pb-16'>
          <Markdown>{GATEWAY_CONFIG_GUIDE}</Markdown>
        </div>
      </div>
    </div>
  )
}
