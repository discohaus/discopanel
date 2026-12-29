import assert from 'node:assert/strict';
import { describe, it } from 'node:test';
import type * as MinecraftVersionsModule from './minecraft-versions';

const { isReleaseVersion, versionTypeBadge, shouldDefaultToAllVersions, filterMinecraftVersions } =
	(await import(
		new URL('./minecraft-versions.ts', import.meta.url).href
	)) as typeof MinecraftVersionsModule;

const SAMPLE_VERSIONS = [
	{ id: '25w02a', type: 'snapshot' },
	{ id: '1.21.4', type: 'release' },
	{ id: '1.21.4-rc3', type: 'snapshot' },
	{ id: '1.21.4-pre1', type: 'snapshot' },
	{ id: '1.20.6', type: 'release' },
	{ id: 'b1.7.3', type: 'old_beta' },
	{ id: 'a1.2.6', type: 'old_alpha' }
] as const;

describe('minecraft-versions', () => {
	it('identifies Mojang release versions including patch releases', () => {
		assert.equal(isReleaseVersion({ id: '1.21.4', type: 'release' }), true);
		assert.equal(isReleaseVersion({ id: '25w02a', type: 'snapshot' }), false);
		assert.equal(isReleaseVersion({ id: 'b1.7.3', type: 'old_beta' }), false);
		assert.equal(isReleaseVersion({ id: 'a1.2.6', type: 'old_alpha' }), false);
	});

	it('maps non-release version types to short display badges', () => {
		assert.equal(versionTypeBadge('release'), null);
		assert.equal(versionTypeBadge(''), null);
		assert.equal(versionTypeBadge('snapshot'), 'snapshot');
		assert.equal(versionTypeBadge('old_beta'), 'beta');
		assert.equal(versionTypeBadge('old_alpha'), 'alpha');
		assert.equal(versionTypeBadge('experimental'), 'experimental');
	});

	it('defaults to all versions only when selected version is a known non-release', () => {
		assert.equal(shouldDefaultToAllVersions(SAMPLE_VERSIONS, ''), false);
		assert.equal(shouldDefaultToAllVersions(SAMPLE_VERSIONS, '1.21.4'), false);
		assert.equal(shouldDefaultToAllVersions(SAMPLE_VERSIONS, '25w02a'), true);
		assert.equal(shouldDefaultToAllVersions(SAMPLE_VERSIONS, 'b1.7.3'), true);
		assert.equal(shouldDefaultToAllVersions(SAMPLE_VERSIONS, 'custom-1.0'), false);
	});

	it('filters to releases only when mode is releases and search is empty', () => {
		const result = filterMinecraftVersions(SAMPLE_VERSIONS, 'releases', '');
		assert.deepEqual(
			result.map((v) => v.id),
			['1.21.4', '1.20.6']
		);
	});

	it('returns all versions when mode is all and search is empty', () => {
		const result = filterMinecraftVersions(SAMPLE_VERSIONS, 'all', '   ');
		assert.deepEqual(
			result.map((v) => v.id),
			['25w02a', '1.21.4', '1.21.4-rc3', '1.21.4-pre1', '1.20.6', 'b1.7.3', 'a1.2.6']
		);
	});

	it('searches across all versions regardless of releases filter mode', () => {
		const snapshotSearch = filterMinecraftVersions(SAMPLE_VERSIONS, 'releases', '25w');
		assert.deepEqual(
			snapshotSearch.map((v) => v.id),
			['25w02a']
		);

		const patchSearch = filterMinecraftVersions(SAMPLE_VERSIONS, 'releases', '1.21.4');
		assert.deepEqual(
			patchSearch.map((v) => v.id),
			['1.21.4', '1.21.4-rc3', '1.21.4-pre1']
		);

		const badgeSearch = filterMinecraftVersions(SAMPLE_VERSIONS, 'releases', 'BETA');
		assert.deepEqual(
			badgeSearch.map((v) => v.id),
			['b1.7.3']
		);
	});
});
