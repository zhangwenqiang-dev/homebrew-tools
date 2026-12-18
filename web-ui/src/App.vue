<script setup>
import { computed, onMounted, ref } from "vue";
import { Connection, DataLine, House, Refresh, Setting, User } from "@element-plus/icons-vue";

const activeView = ref("home");
const loading = ref(true);
const error = ref("");
const profiles = ref([]);
const members = ref([]);
const search = ref("");
const statusFilter = ref("all");
const selectedProfile = ref(null);

const filteredProfiles = computed(() => profiles.value.filter((profile) => {
  const keyword = search.value.trim().toLowerCase();
  const matchesSearch = !keyword || [profile.name, profile.apple_email, profile.region]
    .some((value) => String(value || "").toLowerCase().includes(keyword));
  const matchesStatus = statusFilter.value === "all" || profile.status === statusFilter.value;
  return matchesSearch && matchesStatus;
}));

async function api(path) {
  const response = await fetch(path, { credentials: "include" });
  const body = await response.json().catch(() => ({}));
  if (!response.ok || body.ok === false) throw new Error(body.error || response.statusText);
  return body.data || {};
}

async function loadData() {
  loading.value = true;
  error.value = "";
  try {
    const [profileData, memberData] = await Promise.all([api("/api/profiles"), api("/api/members")]);
    profiles.value = (profileData.profiles || []).map((profile) => ({ ...profile, status: "unknown" }));
    members.value = memberData.members || [];
  } catch (err) {
    error.value = err.message || "数据加载失败";
  } finally {
    loading.value = false;
  }
}

function chooseProfile(profile) {
  selectedProfile.value = profile;
}

onMounted(loadData);
</script>

<template>
  <el-container class="app-shell">
    <el-aside width="236px" class="sidebar">
      <div class="brand"><img src="/assets/connectmac-mark.svg" alt="" /> <span>ConnectMac</span></div>
      <el-menu :default-active="activeView" @select="activeView = $event">
        <el-menu-item index="home"><el-icon><House /></el-icon>首页</el-menu-item>
        <el-menu-item index="members"><el-icon><User /></el-icon>用户管理</el-menu-item>
        <el-menu-item index="profiles"><el-icon><Setting /></el-icon>Profiles</el-menu-item>
      </el-menu>
      <div class="sidebar-foot"><el-icon><Connection /></el-icon> 本机代理状态由 Local Agent 提供</div>
    </el-aside>

    <el-container>
      <el-header class="topbar">
        <div>
          <div class="eyebrow">MAC WORKSPACE</div>
          <h1>{{ activeView === "members" ? "用户管理" : activeView === "profiles" ? "Profiles" : "首页" }}</h1>
        </div>
        <div class="topbar-actions">
          <el-button :icon="Refresh" circle title="刷新" @click="loadData" />
          <el-button type="primary" plain>已登录</el-button>
        </div>
      </el-header>

      <el-main class="content">
        <el-alert v-if="error" :title="error" type="error" show-icon :closable="false" class="notice" />

        <template v-if="activeView !== 'members'">
          <section class="hero-row">
            <div>
              <div class="eyebrow">MANAGED PROFILES</div>
              <h2>Mac 资源总览</h2>
              <p>集中查看 Apple 账号、区域和当前连接状态。</p>
            </div>
            <div class="metric"><strong>{{ profiles.length }}</strong><span>个 Profile</span></div>
          </section>

          <el-card shadow="never" class="toolbar-card">
            <el-input v-model="search" placeholder="搜索 Profile / Apple / region" clearable />
            <el-select v-model="statusFilter" style="width: 150px">
              <el-option label="全部状态" value="all" />
              <el-option label="可用" value="ready" />
              <el-option label="未就绪" value="unknown" />
            </el-select>
          </el-card>

          <el-card shadow="never" class="table-card" v-loading="loading">
            <el-table :data="filteredProfiles" stripe empty-text="没有匹配的 Profile" @row-click="chooseProfile">
              <el-table-column label="Profile" min-width="250">
                <template #default="scope"><strong>{{ scope.row.name }}</strong><small>{{ scope.row.description || "Apple 账号资源" }}</small></template>
              </el-table-column>
              <el-table-column prop="apple_email" label="Apple" min-width="240" />
              <el-table-column label="负责人" min-width="150"><template #default="scope">{{ scope.row.owners?.map((owner) => owner.name || owner.email).join(", ") || "-" }}</template></el-table-column>
              <el-table-column prop="region" label="Region" width="130" />
              <el-table-column label="状态" width="130"><template #default><el-tag type="info" effect="light">待加载</el-tag></template></el-table-column>
              <el-table-column label="操作" width="112" fixed="right"><template #default="scope"><el-button size="small" @click.stop="chooseProfile(scope.row)">选择</el-button></template></el-table-column>
            </el-table>
          </el-card>
        </template>

        <template v-else>
          <section class="hero-row">
            <div><div class="eyebrow">TEAM ACCESS</div><h2>用户管理</h2><p>管理成员、角色和可使用的 Profile。</p></div>
            <div class="metric"><strong>{{ members.length }}</strong><span>位成员</span></div>
          </section>
          <el-card shadow="never" class="table-card" v-loading="loading">
            <el-table :data="members" stripe empty-text="还没有成员">
              <el-table-column label="成员" min-width="250"><template #default="scope"><strong>{{ scope.row.name || "-" }}</strong><small>{{ scope.row.email }}</small></template></el-table-column>
              <el-table-column prop="role" label="角色" width="140" />
              <el-table-column label="状态" width="140"><template #default="scope"><el-tag :type="scope.row.enabled ? 'success' : 'info'">{{ scope.row.enabled ? "启用" : "停用" }}</el-tag></template></el-table-column>
              <el-table-column label="操作" width="120" fixed="right"><template #default><el-button size="small">修改</el-button></template></el-table-column>
            </el-table>
          </el-card>
        </template>
      </el-main>
    </el-container>
  </el-container>
</template>
