import { describe, expect, it } from 'vitest'

import { serverAddress } from './servers'

describe('serverAddress', () => {
  it('is user@host for an SSH server', () => {
    expect(serverAddress({ user: 'deploy', host: '10.0.1.10' })).toBe('deploy@10.0.1.10')
  })

  it('names the runtime and the container for a container', () => {
    expect(
      serverAddress({ user: '', host: 'web', container: 'web', containerKind: 'docker' }),
    ).toBe('docker:web')
    expect(
      serverAddress({ user: 'node', host: 'box', container: 'box', containerKind: 'sandbox' }),
    ).toBe('node@sandbox:box')
    expect(serverAddress({ user: '', host: 'x', container: 'x' })).toBe('docker:x')
  })
})
