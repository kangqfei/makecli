// Skill diff 使用只读预检的最终文件清单（单 Markdown 会保留远端其余文件）。
package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/qfeius/makecli/internal/api"
)

func reconcileSkill(c *api.Client, lock *skillLock, target *manifestTarget, s *skillManifest, mode manifestMode) (AgentSkillDiff, error) {
	d := AgentSkillDiff{Key: s.key, Status: diffAdded}
	key := firstNonEmpty(s.pluginKey, target.skills[s.key])
	req := api.PluginWrite{AppKey: target.beta, Key: key, Source: s.source, DryRun: true, RequestID: agentRequestID("")}
	var remote *api.PluginPackage
	if key != "" {
		p, err := c.GetPlugin(target.beta, key, 0, "files")
		if errors.Is(err, api.ErrNotFound) {
			if mode != manifestDiff {
				return d, fmt.Errorf("missing_remote: %q not found, reconcile properties.pluginKey or the scoped lock before applying", key)
			}
			d.Detail = "missing_remote: reconcile properties.pluginKey or the scoped lock"
			target.skills[s.key] = ""
			return d, nil
		}
		if err != nil {
			return d, err
		}
		if !p.Accepts(api.PluginPackageV1) {
			return d, fmt.Errorf("GetPlugin missing plugin-package-v1 acknowledgement")
		}
		if p.Type != "skill" || p.Package == nil || !digestPattern.MatchString(p.Package.ManifestDigest) {
			return d, fmt.Errorf("invalid remote Skill package")
		}
		remote, req.ExpectedVersion = p.Package, p.Version
		d.Status = diffChanged
	}

	preview, err := previewSkill(c, req)
	if err != nil {
		return d, err
	}
	if skillConflict(preview) {
		// 同名包冲突只说明新建受阻，绝不能拿 existingKey 作为绑定或更新目标。
		if mode == manifestDiff && key == "" {
			d.Detail = "conflict: unmapped Skill, verify properties.pluginKey"
			target.skills[s.key] = ""
			return d, nil
		}
		return d, fmt.Errorf("skill conflict: verify properties.pluginKey and remote version")
	}
	if preview.Status != "ready" || preview.Candidate == nil || !digestPattern.MatchString(preview.Candidate.Package.ManifestDigest) {
		return d, fmt.Errorf("missing ready candidate or invalid manifest digest")
	}
	candidate := &preview.Candidate.Package
	if remote != nil && candidate.ManifestDigest == remote.ManifestDigest {
		d.Status = diffUnchanged
	}
	d.Detail = skillChangeSummary(remote, candidate, preview.Warnings)
	target.skills[s.key] = key
	if key != "" {
		target.verifiedSkills[s.key] = true
	}
	if mode != manifestApply {
		return d, nil
	}

	if err := lock.checkUnchanged(target.scope, s.key); err != nil {
		return d, err
	}

	entry := skillLockEntry{PluginKey: key, Version: req.ExpectedVersion, ManifestDigest: candidate.ManifestDigest}
	publishedReqID := ""
	if d.Status != diffUnchanged {
		req.Source.ExpectedManifestDigest = candidate.ManifestDigest
		req.RequestID, req.DryRun = agentRequestID(""), false
		publishedReqID = req.RequestID
		receipt, err := publishSkill(c, req)
		if err != nil {
			return d, err
		}
		entry.PluginKey, entry.Version = receipt.Plugin.Key, receipt.Plugin.Version
	}
	if err := lock.remember(target.scope, s.key, entry); err != nil {
		msg := fmt.Sprintf("verified pluginKey=%s version=%d digest=%s", entry.PluginKey, entry.Version, entry.ManifestDigest)
		if publishedReqID != "" {
			msg += " requestId=" + publishedReqID
		}
		msg += " but could not save Skill lock"
		return d, &commandErrorContext{
			Stage:          "skill_lock_save",
			ResourceKey:    s.key,
			RequestID:      publishedReqID,
			PluginKey:      entry.PluginKey,
			Version:        entry.Version,
			ManifestDigest: entry.ManifestDigest,
			Message:        msg,
			Err:            err,
		}
	}
	target.skills[s.key] = entry.PluginKey
	target.verifiedSkills[s.key] = true
	return d, nil
}

func skillChangeSummary(remote, candidate *api.PluginPackage, warnings []json.RawMessage) string {
	security := 0
	for _, raw := range warnings {
		var warning struct {
			Code string `json:"code"`
		}
		if json.Unmarshal(raw, &warning) == nil && strings.HasPrefix(warning.Code, "security_") {
			security++
		}
	}
	if candidate.Files == nil || remote != nil && remote.Files == nil {
		return fmt.Sprintf("file list unavailable, security warnings=%d", security)
	}
	old := make(map[string]api.FileEntry)
	if remote != nil {
		for _, file := range remote.Files {
			old[file.Path] = file
		}
	}
	added, modified := 0, 0
	for _, file := range candidate.Files {
		if prev, ok := old[file.Path]; !ok {
			added++
		} else if file != prev {
			modified++
		}
		delete(old, file.Path)
	}
	return fmt.Sprintf("files added=%d modified=%d removed=%d, security warnings=%d", added, modified, len(old), security)
}
